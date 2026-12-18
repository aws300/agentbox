package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	// clockSkew is the tolerance when comparing iat, exp and nbf with now.
	clockSkew = 60 * time.Second
	// defaultMaxTokenTTL bounds exp - iat when the issuer sets no bound.
	defaultMaxTokenTTL = time.Hour
	// maxTokenBytes bounds the token before any of it is parsed.
	maxTokenBytes = 16 << 10
	// retryAfter is the hint sent with 503.
	retryAfter = 5 * time.Second

	// wagAssertionTyp is the JOSE typ of a Workload Authorization Grant
	// assertion (reference/sources/wag/draft-carleton-workload-authz-grant-02.txt).
	// Such an assertion is addressed to the authorization server and is
	// never an access token here, whatever the issuer's rule says.
	wagAssertionTyp = "oauth-wag+jwt"

	msgInvalid = "invalid access token"
)

// parseAlgorithms is what the parser accepts at all; each issuer then
// narrows it to its registered list. There is no symmetric algorithm and no
// "none" in it.
var parseAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512,
	jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512,
	jose.EdDSA,
}

// Option adjusts a Verifier. The defaults are for production.
type Option func(*Verifier)

// WithHTTPClient sets the client that fetches discovery documents and key
// sets. The default has a 10 s timeout and does not follow redirects.
func WithHTTPClient(c *http.Client) Option {
	return func(v *Verifier) { v.fetch.client = c }
}

// WithClock sets the source of the current time.
func WithClock(now func() time.Time) Option {
	return func(v *Verifier) { v.fetch.now = now }
}

// WithMinRefreshInterval sets the least time between two fetches of one
// issuer's keys. Default: one minute.
func WithMinRefreshInterval(d time.Duration) Option {
	return func(v *Verifier) { v.fetch.minRefresh = d }
}

// WithKeyLifetime sets the age at which cached keys are refreshed and the
// age beyond which they are no longer used when the issuer cannot be
// reached. Defaults: 15 minutes and one hour.
func WithKeyLifetime(refreshAfter, maxStale time.Duration) Option {
	return func(v *Verifier) {
		v.fetch.refreshAfter = refreshAfter
		v.fetch.maxStale = max(refreshAfter, maxStale)
	}
}

// issuer is one registered issuer, ready to verify.
type issuer struct {
	cfg        *config.Issuer
	audience   string
	algorithms map[string]bool
	maxTTL     time.Duration
	keys       *keySet
}

// Verifier verifies access tokens of the registered issuers.
type Verifier struct {
	store     core.Store
	fetch     *fetcher
	issuers   map[string]*issuer
	order     []string
	publicURL string
}

// New builds the verifier of cfg's issuers and loads their keys. It fails if
// any issuer's discovery document or key set cannot be loaded: agentbox does
// not start with an issuer it cannot verify.
func New(ctx context.Context, cfg *config.Config, store core.Store, opts ...Option) (*Verifier, error) {
	if cfg == nil || store == nil {
		return nil, errors.New("identity: config and store are required")
	}

	if len(cfg.Issuers) == 0 {
		return nil, errors.New("identity: at least one issuer is required")
	}

	v := &Verifier{
		store: store,
		fetch: &fetcher{
			client:       defaultHTTPClient(),
			now:          time.Now,
			minRefresh:   defaultMinRefresh,
			refreshAfter: defaultRefreshAfter,
			maxStale:     defaultMaxStale,
		},
		issuers:   make(map[string]*issuer, len(cfg.Issuers)),
		publicURL: strings.TrimRight(cfg.Server.PublicURL, "/"),
	}

	for _, opt := range opts {
		opt(v)
	}

	for i := range cfg.Issuers {
		ic := &cfg.Issuers[i]

		is, err := v.newIssuer(ic, cfg.Server.PublicURL)
		if err != nil {
			return nil, fmt.Errorf("identity: issuer %q: %w", ic.Name, err)
		}

		if _, dup := v.issuers[ic.Issuer]; dup {
			return nil, fmt.Errorf("identity: issuer %q is registered twice", ic.Issuer)
		}

		_, err = is.keys.refresh(ctx, true)
		if err != nil {
			return nil, fmt.Errorf("identity: issuer %q: %w", ic.Name, err)
		}

		v.issuers[ic.Issuer] = is
		v.order = append(v.order, ic.Issuer)
	}

	return v, nil
}

func (v *Verifier) newIssuer(ic *config.Issuer, publicURL string) (*issuer, error) {
	is := &issuer{
		cfg:        ic,
		audience:   ic.Audience,
		algorithms: make(map[string]bool, len(ic.Algorithms)),
		maxTTL:     ic.MaxTokenTTL.Or(defaultMaxTokenTTL),
		keys:       &keySet{fetch: v.fetch, issuer: ic.Issuer, discovery: ic.Discovery, jwks: ic.JWKS},
	}

	if is.audience == "" {
		is.audience = publicURL
	}

	switch {
	case ic.Issuer == "":
		return nil, errors.New("issuer is required")
	case is.audience == "":
		return nil, errors.New("audience or server.public_url is required")
	case (ic.Discovery == "") == (ic.JWKS == ""):
		return nil, errors.New("exactly one of discovery and jwks is required")
	case len(ic.Partition) == 0:
		return nil, errors.New("partition is required")
	case len(ic.PrincipalKinds) == 0:
		return nil, errors.New("principal_kinds is required")
	case is.maxTTL <= 0:
		return nil, errors.New("max_token_ttl must be positive")
	}

	for _, alg := range ic.Algorithms {
		ok := false

		for _, known := range parseAlgorithms {
			ok = ok || string(known) == alg
		}

		if !ok {
			return nil, fmt.Errorf("algorithm %q is not an asymmetric signature algorithm", alg)
		}

		is.algorithms[alg] = true
	}

	if len(is.algorithms) == 0 {
		return nil, errors.New("algorithms is required")
	}

	return is, nil
}

// reject is a bad credential: 401. reason names what failed in terms of
// claim names and never contains the token or a claim value.
func reject(reason error) *core.Error {
	return &core.Error{Code: core.CodeUnauthenticated, Message: msgInvalid, Cause: reason}
}

func rejectf(format string, args ...any) *core.Error {
	return reject(fmt.Errorf(format, args...))
}

// Verify checks rawToken in the order of docs/architecture.zh.md §5.3 and
// returns the principal it stands for. A bad credential is an Unauthenticated
// error; keys or the revocation list being out of reach is Unavailable. No
// other outcome exists: nothing is accepted that was not fully checked.
func (v *Verifier) Verify(ctx context.Context, rawToken string) (*core.Principal, error) {
	if rawToken == "" {
		return nil, core.Unauthenticated("missing access token")
	}

	if len(rawToken) > maxTokenBytes {
		return nil, rejectf("the token is larger than %d bytes", maxTokenBytes)
	}

	sig, err := jose.ParseSignedCompact(rawToken, parseAlgorithms)
	if err != nil || len(sig.Signatures) != 1 {
		return nil, rejectf("not a signed JWT with an accepted algorithm")
	}

	// Step 1. The unverified payload is read for one purpose: to pick the
	// registered issuer whose keys must verify the token.
	var unverified struct {
		Issuer string `json:"iss"`
	}

	if json.Unmarshal(sig.UnsafePayloadWithoutVerification(), &unverified) != nil {
		return nil, rejectf("the payload is not a JSON object")
	}

	is, ok := v.issuers[unverified.Issuer]
	if !ok {
		return nil, rejectf("the issuer is not registered")
	}

	// Steps 2 and 3. Keys come from the issuer's registration. The header's
	// alg and kid only select among them; jku, jwk, x5u and x5c are never
	// read.
	header := sig.Signatures[0].Protected
	if !is.algorithms[header.Algorithm] {
		return nil, rejectf("algorithm %q is not registered for the issuer", header.Algorithm)
	}

	payload, err := is.verifySignature(ctx, sig, header.KeyID, header.Algorithm)
	if err != nil {
		return nil, err
	}

	var c claims

	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()

	if dec.Decode(&c) != nil || c == nil {
		return nil, rejectf("the payload is not a JSON object")
	}

	if iss, _ := c["iss"].(string); iss != is.cfg.Issuer {
		return nil, rejectf("the issuer changed between selection and verification")
	}

	// Step 4.
	if !hasAudience(c["aud"], is.audience) {
		return nil, rejectf("the audience does not include this service")
	}

	// Step 5.
	exp, err := is.checkTimes(c, v.fetch.now())
	if err != nil {
		return nil, reject(err)
	}

	// Step 6.
	typ, _ := header.ExtraHeaders[jose.HeaderType].(string)

	err = is.checkAccessToken(c, typ)
	if err != nil {
		return nil, reject(err)
	}

	// Step 7.
	p, err := mapClaims(is.cfg, c)
	if err != nil {
		return nil, reject(err)
	}

	p.ExpiresAt = exp
	p.TokenHash = TokenHash(rawToken)

	if jti, _ := c["jti"].(string); jti != "" {
		p.TokenID = TokenID(p.Issuer, jti)
	} else {
		p.TokenID = tokenIDFromToken(p.Issuer, rawToken)
	}

	err = v.checkRevocation(ctx, p)
	if err != nil {
		return nil, err
	}

	return p, nil
}

// verifySignature returns the payload once a registered key verified it.
func (is *issuer) verifySignature(
	ctx context.Context, sig *jose.JSONWebSignature, kid, alg string,
) ([]byte, error) {
	keys, err := is.keys.candidates(ctx, kid, alg)
	if err != nil {
		return nil, core.Unavailable("token verification is temporarily unavailable", retryAfter, err)
	}

	for i := range keys {
		payload, verifyErr := sig.Verify(keys[i].Key)
		if verifyErr == nil {
			return payload, nil
		}
	}

	if len(keys) == 0 {
		return nil, rejectf("no registered key of the issuer matches the token")
	}

	return nil, rejectf("the signature does not verify")
}

// hasAudience reports whether aud, a string or an array of strings, contains
// want.
func hasAudience(aud any, want string) bool {
	switch x := aud.(type) {
	case string:
		return x == want
	case []any:
		for _, item := range x {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	}

	return false
}

// numericDate reads a NumericDate claim (RFC 7519 §2).
func numericDate(c claims, name string) (time.Time, bool, error) {
	v, ok := c[name]
	if !ok {
		return time.Time{}, false, nil
	}

	n, isNumber := v.(json.Number)
	if !isNumber {
		return time.Time{}, true, fmt.Errorf("claim %q is not a number", name)
	}

	f, err := n.Float64()
	if err != nil || f <= 0 || f > 1e11 {
		return time.Time{}, true, fmt.Errorf("claim %q is not a valid time", name)
	}

	sec := int64(f)

	return time.Unix(sec, int64((f-float64(sec))*float64(time.Second))), true, nil
}

// checkTimes checks iat, exp and nbf against now with the allowed skew, and
// the lifetime the token was issued with against the issuer's bound. It
// returns exp.
func (is *issuer) checkTimes(c claims, now time.Time) (time.Time, error) {
	iat, hasIAT, err := numericDate(c, "iat")
	if err != nil {
		return time.Time{}, err
	}

	exp, hasEXP, err := numericDate(c, "exp")
	if err != nil {
		return time.Time{}, err
	}

	if !hasIAT || !hasEXP {
		return time.Time{}, errors.New("iat and exp are required")
	}

	nbf, hasNBF, err := numericDate(c, "nbf")
	if err != nil {
		return time.Time{}, err
	}

	switch ttl := exp.Sub(iat); {
	case ttl <= 0:
		return time.Time{}, errors.New("exp is not after iat")
	case ttl > is.maxTTL:
		return time.Time{}, errors.New("the token lifetime exceeds max_token_ttl")
	case iat.After(now.Add(clockSkew)):
		return time.Time{}, errors.New("the token was issued in the future")
	case !now.Before(exp.Add(clockSkew)):
		return time.Time{}, errors.New("the token has expired")
	case hasNBF && nbf.After(now.Add(clockSkew)):
		return time.Time{}, errors.New("the token is not valid yet")
	}

	return exp, nil
}

// mediaType normalizes a JOSE typ: case-insensitive, with the optional
// "application/" prefix removed (RFC 7515 §4.1.9).
func mediaType(typ string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(typ)), "application/")
}

// checkAccessToken tells an access token from the issuer's other tokens.
//
// UNVERIFIED (architecture §12 item 10): the rule and the claim mapping have
// been checked against locally signed samples only, not against tokens issued
// by a real deployment of the authorization server.
func (is *issuer) checkAccessToken(c claims, typ string) error {
	typ = mediaType(typ)
	if typ == wagAssertionTyp {
		return errors.New("a workload grant assertion is not an access token")
	}

	// A token bound to a key (RFC 9449) is only valid together with a DPoP
	// proof of each request. The Bearer entrance cannot check one, so it
	// does not accept the token (architecture §5.3; DPoP is phase 4).
	if _, bound := c.lookup("cnf.jkt"); bound {
		return errors.New("a key-bound token is not accepted as a bearer token")
	}

	at := is.cfg.AccessToken

	if len(at.Typ) > 0 {
		ok := false

		for _, want := range at.Typ {
			ok = ok || (typ != "" && mediaType(want) == typ)
		}

		if !ok {
			return errors.New("the typ header is not an access token type of the issuer")
		}
	}

	err := rule{required: at.Required, absent: at.Absent, equals: at.Equals}.check(c)
	if err != nil {
		return fmt.Errorf("not an access token: %w", err)
	}

	return nil
}

// checkRevocation looks the token and its subject up on the revocation list.
// A list that cannot be read is 503: the token is not accepted on the
// assumption that it was not revoked.
func (v *Verifier) checkRevocation(ctx context.Context, p *core.Principal) error {
	for _, key := range []string{
		TokenRevocationKey(p.TokenID),
		SubjectRevocationKey(p.Issuer, p.Partition, p.Subject),
	} {
		revoked, err := v.store.Revoked(ctx, key)
		if err != nil {
			return core.Unavailable("token verification is temporarily unavailable", retryAfter, err)
		}

		if revoked {
			return rejectf("the token or its subject is revoked")
		}
	}

	return nil
}
