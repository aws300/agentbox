package identity

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Bounds of key retrieval.
const (
	fetchTimeout  = 10 * time.Second
	maxDocument   = 1 << 20
	maxKeys       = 100
	minRSAKeyBits = 2048

	// defaultMinRefresh is the least time between two fetches of one
	// issuer's keys, whatever tokens arrive.
	defaultMinRefresh = time.Minute
	// defaultRefreshAfter is the age at which cached keys are refreshed in
	// the background of a request.
	defaultRefreshAfter = 15 * time.Minute
	// defaultMaxStale is the age beyond which cached keys are no longer
	// used when the issuer cannot be reached: a key the issuer has
	// withdrawn is trusted for at most this long.
	defaultMaxStale = time.Hour
)

// errKeysUnavailable marks a failure to obtain keys, as opposed to a bad
// token. Verify turns it into 503.
var errKeysUnavailable = errors.New("signing keys unavailable")

// fetcher retrieves the documents of registered issuers.
type fetcher struct {
	client *http.Client
	now    func() time.Time

	minRefresh   time.Duration
	refreshAfter time.Duration
	maxStale     time.Duration
}

// defaultHTTPClient does not follow redirects: keys come from the registered
// address and from nowhere it points to.
func defaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout: fetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// checkURL accepts https, and http for a loopback host only.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}

	host := u.Hostname()
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"

	if u.Host == "" || u.User != nil || (u.Scheme != "https" && (u.Scheme != "http" || !loopback)) {
		return fmt.Errorf("%q is not an https URL", raw)
	}

	return nil
}

// getJSON fetches a JSON document of bounded size.
func (f *fetcher) getJSON(ctx context.Context, rawURL string, into any) error {
	err := checkURL(rawURL)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return fmt.Errorf("get %s: %w", rawURL, err)
	}

	req.Header.Set("Accept", "application/json")

	resp, err := f.client.Do(req)
	if err != nil {
		return fmt.Errorf("get %s: %w", rawURL, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("get %s: status %d", rawURL, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocument+1))
	if err != nil {
		return fmt.Errorf("get %s: %w", rawURL, err)
	}

	if len(body) > maxDocument {
		return fmt.Errorf("get %s: document larger than %d bytes", rawURL, maxDocument)
	}

	err = json.Unmarshal(body, into)
	if err != nil {
		return fmt.Errorf("get %s: %w", rawURL, err)
	}

	return nil
}

// keySet is the cached key set of one registered issuer.
type keySet struct {
	fetch     *fetcher
	issuer    string
	discovery string
	jwks      string

	mu       sync.RWMutex
	keys     []jose.JSONWebKey
	loadedAt time.Time

	// refreshMu serializes fetches. lastAttempt and lastErr belong to it.
	refreshMu   sync.Mutex
	lastAttempt time.Time
	lastErr     error
}

// load fetches the keys from the registered JWKS, or from the JWKS named by
// the registered discovery document, whose issuer must be the registered one.
func (k *keySet) load(ctx context.Context) ([]jose.JSONWebKey, error) {
	jwksURL := k.jwks

	if k.discovery != "" {
		var doc struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}

		err := k.fetch.getJSON(ctx, k.discovery, &doc)
		if err != nil {
			return nil, fmt.Errorf("discovery: %w", err)
		}

		if doc.Issuer != k.issuer {
			return nil, fmt.Errorf("discovery: the document is for issuer %q, not %q", doc.Issuer, k.issuer)
		}

		if doc.JWKSURI == "" {
			return nil, errors.New("discovery: the document has no jwks_uri")
		}

		jwksURL = doc.JWKSURI
	}

	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}

	err := k.fetch.getJSON(ctx, jwksURL, &set)
	if err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}

	if len(set.Keys) > maxKeys {
		return nil, fmt.Errorf("jwks: more than %d keys", maxKeys)
	}

	keys := make([]jose.JSONWebKey, 0, len(set.Keys))

	for _, raw := range set.Keys {
		var key jose.JSONWebKey

		// A key of a type this build does not know is skipped, so an
		// issuer can publish a new kind of key next to the ones in use.
		if key.UnmarshalJSON(raw) != nil || !usable(&key) {
			continue
		}

		keys = append(keys, key)
	}

	if len(keys) == 0 {
		return nil, errors.New("jwks: no usable public signing key")
	}

	return keys, nil
}

// usable reports whether key is a public signature verification key.
func usable(key *jose.JSONWebKey) bool {
	if !key.Valid() || !key.IsPublic() || (key.Use != "" && key.Use != "sig") {
		return false
	}

	if pub, ok := key.Key.(*rsa.PublicKey); ok && pub.N.BitLen() < minRSAKeyBits {
		return false
	}

	return true
}

// fits reports whether key can verify a signature made with alg.
func fits(key *jose.JSONWebKey, alg string) bool {
	if key.Algorithm != "" && key.Algorithm != alg {
		return false
	}

	switch pub := key.Key.(type) {
	case *rsa.PublicKey:
		return strings.HasPrefix(alg, "RS") || strings.HasPrefix(alg, "PS")
	case *ecdsa.PublicKey:
		want := map[string]string{"ES256": "P-256", "ES384": "P-384", "ES512": "P-521"}[alg]

		return want != "" && pub.Curve.Params().Name == want
	case ed25519.PublicKey:
		return alg == string(jose.EdDSA)
	default:
		return false
	}
}

// refresh fetches the keys unless a fetch was made less than minRefresh ago.
// It reports whether it fetched, and the outcome of the latest fetch: an
// error means the issuer's keys cannot be obtained right now.
//
// With wait false it gives up when another request is already fetching.
func (k *keySet) refresh(ctx context.Context, wait bool) (bool, error) {
	if wait {
		k.refreshMu.Lock()
	} else if !k.refreshMu.TryLock() {
		return false, nil
	}

	defer k.refreshMu.Unlock()

	now := k.fetch.now()
	if !k.lastAttempt.IsZero() && now.Sub(k.lastAttempt) < k.fetch.minRefresh {
		return false, k.lastErr
	}

	k.lastAttempt = now

	// The fetch serves every later request too: it must not die with the
	// one that happened to trigger it.
	keys, err := k.load(context.WithoutCancel(ctx))
	k.lastErr = err

	if err != nil {
		return true, err
	}

	k.mu.Lock()
	k.keys, k.loadedAt = keys, now
	k.mu.Unlock()

	return true, nil
}

func (k *keySet) snapshot() ([]jose.JSONWebKey, time.Time) {
	k.mu.RLock()
	defer k.mu.RUnlock()

	return k.keys, k.loadedAt
}

// candidates returns the registered keys that may have signed a token with
// the given key ID and algorithm. No candidate means the token is not signed
// by a key of the issuer; an error wrapping errKeysUnavailable means the keys
// could not be obtained, which is never taken as either answer.
func (k *keySet) candidates(ctx context.Context, kid, alg string) ([]jose.JSONWebKey, error) {
	keys, loadedAt := k.snapshot()

	age := k.fetch.now().Sub(loadedAt)
	if age >= k.fetch.refreshAfter {
		stale := age >= k.fetch.maxStale

		// Keys past maxStale are not used at all: such a request waits for
		// the fetch instead of going ahead with what is cached.
		_, err := k.refresh(ctx, stale)
		if err != nil && stale {
			return nil, fmt.Errorf("%w: %w", errKeysUnavailable, err)
		}

		keys, _ = k.snapshot()
	}

	found := match(keys, kid, alg)
	if len(found) > 0 || kid == "" || known(keys, kid) {
		return found, nil
	}

	// An unknown key ID is how a rotated key first shows up. The minimum
	// interval keeps a flood of made-up key IDs from reaching the issuer.
	_, err := k.refresh(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errKeysUnavailable, err)
	}

	keys, _ = k.snapshot()

	return match(keys, kid, alg), nil
}

func known(keys []jose.JSONWebKey, kid string) bool {
	for i := range keys {
		if keys[i].KeyID == kid {
			return true
		}
	}

	return false
}

func match(keys []jose.JSONWebKey, kid, alg string) []jose.JSONWebKey {
	var out []jose.JSONWebKey

	for i := range keys {
		if (kid == "" || keys[i].KeyID == kid) && fits(&keys[i], alg) {
			out = append(out, keys[i])
		}
	}

	return out
}
