// JSON v2 / runtime/secret experimental notes for the server package.
//
// runtime/secret (Go 1.26, experimental, not yet importable): When
// GOEXPERIMENT=runtimesecret is enabled, sensitive operations (encryption,
// token handling) can be wrapped with runtime/secret.Do() to ensure stack
// frames and registers are zeroed after execution, preventing sensitive data
// leaks via memory inspection. This is a planned Go feature; the package
// cannot be imported until it graduates from experimental status. The API
// surface is subject to change.
//
// Example of the planned usage:
//
//	import "runtime/secret"
//	secret.Do(func() {
//	    // ... sensitive operation ...
//	})

package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/ti/common-go/log"
)

// Cookie names used to persist OIDC tokens in the browser.
const (
	CookieRefreshName = "credentials_refresh"
	CookieTokenName   = "credentials_token"

	// clockSkewSlack is subtracted from IdP-reported expiries when we compute
	// cookie Max-Age so a cookie never looks valid on the wire while the IdP
	// has already rejected it.
	clockSkewSlack = 60 * time.Second

	// defaultRefreshMaxAge is used when the IdP does not return refresh_expires_in.
	defaultRefreshMaxAge = 30 * 24 * time.Hour
	// defaultTokenMaxAge is used when the IdP does not return expires_in.
	defaultTokenMaxAge = 1 * time.Hour

	// aesKeySize is the required AES-256 key length in bytes.
	aesKeySize = 32
)

// Static errors (err113); dynamic detail is attached via %w wrapping.
var (
	errInvalidCookieMode = errors.New("invalid CREDENTIALS_COOKIE value: the viewer keeps its session in " +
		"host-only cookies, leave the variable unset or set it to 'true'")
	errKeySize         = errors.New("cookie key must be 32 bytes")
	errCiphertextShort = errors.New("ciphertext too short")
)

// jwtFormat matches three base64url-encoded segments separated by dots — a
// shallow format check, not a cryptographic validation.
var jwtFormat = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)

// IsJWTFormat reports whether s looks like a signed JWT.
func IsJWTFormat(s string) bool {
	return jwtFormat.MatchString(s)
}

// CookieManager encrypts, decrypts, and serializes the session cookies.
//
// The cookies are HttpOnly, host-only (no Domain attribute) and
// SameSite=Strict. Strict works for this single-page app because the
// document itself needs no cookie: a visitor arriving from a chat link or
// from the identity provider gets the static page, and the page's own
// same-origin calls then carry the session. It also means that no request
// another site starts ever carries it.
//
// The encrypted payload format is: base64(nonce || ciphertext || tag).
// Primary key is used for encrypt+decrypt; previous key, when present, is
// tried as a decrypt-only fallback to support zero-downtime key rotation.
type CookieManager struct {
	primary cipher.AEAD
	fallbk  cipher.AEAD // may be nil
}

// NewCookieManagerFromEnv reads the COOKIE_KEY and COOKIE_KEY_PREVIOUS
// environment variables and returns the CookieManager of the viewer's
// sessions. Cookie sessions are always on: CREDENTIALS_COOKIE may be unset or
// "true", any other value is an error.
func NewCookieManagerFromEnv() (*CookieManager, error) {
	if mode := os.Getenv("CREDENTIALS_COOKIE"); mode != "" && mode != "true" {
		return nil, fmt.Errorf("%w: got %q", errInvalidCookieMode, mode)
	}

	primaryB64 := os.Getenv("COOKIE_KEY")
	fallbackB64 := os.Getenv("COOKIE_KEY_PREVIOUS")

	primary, err := loadPrimaryKey(primaryB64)
	if err != nil {
		return nil, err
	}

	var fallback cipher.AEAD

	if fallbackB64 != "" {
		fallback, err = newAEADFromBase64(fallbackB64)
		if err != nil {
			return nil, fmt.Errorf("parse COOKIE_KEY_PREVIOUS: %w", err)
		}
	}

	return &CookieManager{primary: primary, fallbk: fallback}, nil
}

// loadPrimaryKey returns the primary AEAD from the base64 key, or generates a
// random ephemeral key when none is configured.
func loadPrimaryKey(primaryB64 string) (cipher.AEAD, error) {
	if primaryB64 != "" {
		primary, err := newAEADFromBase64(primaryB64)
		if err != nil {
			return nil, fmt.Errorf("parse COOKIE_KEY: %w", err)
		}

		return primary, nil
	}

	key := make([]byte, aesKeySize)

	_, err := rand.Read(key)
	if err != nil {
		return nil, fmt.Errorf("generate random cookie key: %w", err)
	}

	primary, err := newAEAD(key)
	if err != nil {
		return nil, err
	}

	log.Action("CookieKey").Warn(
		"COOKIE_KEY not set — generated a random ephemeral key; " +
			"all sessions will be invalidated on pod restart",
	)

	return primary, nil
}

// Encrypt wraps AES-GCM + base64 encoding. Output is safe to use as a cookie value.
func (cm *CookieManager) Encrypt(plaintext string) (string, error) {
	nonce := make([]byte, cm.primary.NonceSize())

	_, err := io.ReadFull(rand.Reader, nonce)
	if err != nil {
		return "", fmt.Errorf("read nonce: %w", err)
	}

	sealed := cm.primary.Seal(nonce, nonce, []byte(plaintext), nil)

	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decrypt reverses Encrypt. Tries the primary key first, then the fallback.
func (cm *CookieManager) Decrypt(encoded string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("base64 decode: %w", err)
	}

	plain, err := decryptWith(cm.primary, raw)
	if err == nil {
		return plain, nil
	}

	if cm.fallbk == nil {
		return "", err
	}

	plain, err = decryptWith(cm.fallbk, raw)
	if err != nil {
		return "", err
	}

	return plain, nil
}

// BuildRefreshCookie constructs the Set-Cookie value for credentials_refresh.
// refreshExpiresIn is seconds from the IdP; pass 0 to fall back to 30d.
// The cookie is host-only: it carries no Domain attribute.
func (cm *CookieManager) BuildRefreshCookie(
	refreshToken string, refreshExpiresIn int32, secure bool,
) (*http.Cookie, error) {
	maxAge := maxAgeFromExpires(refreshExpiresIn, defaultRefreshMaxAge)

	return cm.buildCookie(CookieRefreshName, refreshToken, maxAge, secure)
}

// BuildTokenCookie returns the Set-Cookie value of the session cookie, which
// holds the ACCESS token: the token agentbox verifies, and so the one the view
// handlers forward. The ID token is never stored. Returns (nil, nil) when the
// access token is not a JWT: such a token could not be verified by agentbox
// either, so there is no session to keep.
//
//nolint:nilnil // (nil, nil) signals "no suitable JWT, skip the cookie".
func (cm *CookieManager) BuildTokenCookie(
	accessToken string, expiresIn int32, secure bool,
) (*http.Cookie, error) {
	if !IsJWTFormat(accessToken) {
		return nil, nil
	}

	payload := accessToken

	maxAge := maxAgeFromExpires(expiresIn, defaultTokenMaxAge)

	return cm.buildCookie(CookieTokenName, payload, maxAge, secure)
}

// BuildClearCookie returns a Set-Cookie that instructs the browser to delete
// the named cookie (Max-Age=0).
func (cm *CookieManager) BuildClearCookie(name string, secure bool) *http.Cookie {
	//nolint:gosec // Secure is intentionally configurable (DEV_INSECURE_COOKIES) for local dev.
	c := &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Secure:   secure,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
	return c
}

// ClearAll writes both credentials_refresh and credentials_token clear cookies
// to the given response header map.
func (cm *CookieManager) ClearAll(headers http.Header, secure bool) {
	headers.Add("Set-Cookie", cm.BuildClearCookie(CookieRefreshName, secure).String())
	headers.Add("Set-Cookie", cm.BuildClearCookie(CookieTokenName, secure).String())
}

func (cm *CookieManager) buildCookie(
	name, payload string, maxAge time.Duration, secure bool,
) (*http.Cookie, error) {
	enc, err := cm.Encrypt(payload)
	if err != nil {
		return nil, err
	}

	//nolint:gosec // Secure is intentionally configurable (DEV_INSECURE_COOKIES) for local dev.
	c := &http.Cookie{
		Name:     name,
		Value:    enc,
		Path:     "/",
		MaxAge:   int(maxAge.Seconds()),
		Secure:   secure,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
	return c, nil
}

// maxAgeFromExpires returns expiresIn − 1min (for clock-skew slack), or the
// default when expiresIn is zero. Guarantees a positive result.
func maxAgeFromExpires(expiresIn int32, fallback time.Duration) time.Duration {
	if expiresIn <= 0 {
		return fallback - clockSkewSlack
	}

	d := time.Duration(expiresIn)*time.Second - clockSkewSlack
	if d <= 0 {
		d = clockSkewSlack // absurdly short lived — emit something minimally usable
	}

	return d
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != aesKeySize {
		return nil, fmt.Errorf("%w, got %d", errKeySize, len(key))
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("new aes cipher: %w", err)
	}

	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("new gcm: %w", err)
	}

	return aead, nil
}

func newAEADFromBase64(s string) (cipher.AEAD, error) {
	key, err := decodeKey(s)
	if err != nil {
		return nil, err
	}

	return newAEAD(key)
}

// decodeKey accepts both standard base64 and URL-safe base64 (with or without padding).
func decodeKey(s string) ([]byte, error) {
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}

	var lastErr error

	for _, enc := range encodings {
		b, err := enc.DecodeString(s)
		if err == nil {
			return b, nil
		}

		lastErr = err
	}

	return nil, fmt.Errorf("decode cookie key: %w", lastErr)
}

func decryptWith(aead cipher.AEAD, raw []byte) (string, error) {
	ns := aead.NonceSize()
	if len(raw) < ns {
		return "", errCiphertextShort
	}

	nonce, ct := raw[:ns], raw[ns:]

	plain, err := aead.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", fmt.Errorf("aead open: %w", err)
	}

	return string(plain), nil
}
