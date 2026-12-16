// Package relay re-signs a verified identity for exactly one downstream hop
// (docs/architecture.zh.md §5.7). A relay token is a short-lived JWT signed
// with an asymmetric KMS key. It restates, for one audience, an identity that
// agentbox has already verified: the inbound token is never forwarded, and an
// agent never sees a relay token.
//
// The package is not an authorization server. It has no login, no user store,
// no client registration and no token endpoint; Handler publishes a discovery
// document and the public keys so that AWS (STS, and the JWT authorizers of
// AgentCore Gateway, Harness and Runtime) can verify signatures.
//
// Two kinds of token are minted:
//
//   - Token, for a hop that verifies JWTs itself (layer 2 of §5.7).
//   - STSToken and BackgroundSTSToken, for sts:AssumeRoleWithWebIdentity
//     (layer 1 of §5.7). They carry the session tags and the source identity
//     in the claims AWS defines, and are used by internal/awscreds only.
//
// # Rotating the signing key
//
// Tokens are always signed with relay.kms_key_id. The key set can publish
// further keys, relay.additional_kms_key_ids, that are never signed with. A
// verifier caches the key set (it is served with max-age=300, and AWS keeps
// its own cache whose lifetime agentbox does not control), so a key must be
// in the published set before the first token it signs, and must stay there
// until the last token it signed has expired. The kid of a key is its RFC
// 7638 thumbprint, so every key keeps its kid in either role. To replace
// key A with key B, without an outage:
//
//  1. Create B (same usage, SIGN_VERIFY). Allow the pod role kms:GetPublicKey
//     on B. Set additional_kms_key_ids: [B] and roll out. The key set now
//     holds A and B; tokens are still signed with A.
//  2. Wait until every verifier has fetched the new key set: at least the
//     five minutes of max-age, and in practice an hour or more, because the
//     refresh interval of STS and of the AgentCore JWT authorizers is not
//     documented in the pages saved under reference/ (UNVERIFIED). Check by
//     fetching <issuer>/jwks.json from outside.
//  3. Allow the pod role kms:Sign on B. Set kms_key_id: B and
//     additional_kms_key_ids: [A], and roll out. During the rollout some
//     replicas sign with A and some with B; both keys are published by
//     every replica, old and new, so both verify.
//  4. Wait for the longest token lifetime (relay.max_ttl, at most five
//     minutes) after the last replica that signs with A has stopped, plus
//     the clock skew a verifier allows. No valid token signed with A is
//     left.
//  5. Remove A from additional_kms_key_ids, roll out, and only then remove
//     the pod role's access to A and schedule A for deletion.
//
// Skipping step 2 makes verifiers that still cache the old key set reject
// tokens signed with B until they refresh. Reverting step 3 before step 5 is
// safe at any time, because both keys are still published.
package relay

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// MaxTTL is the longest lifetime of a relay token, and the default.
const MaxTTL = 5 * time.Minute

// STSAudience is the audience of a token exchanged at AWS STS.
const STSAudience = "sts.amazonaws.com"

// The claims AWS reads from a web identity token
// (reference/sources/aws-iam/id_session-tags.md, "Nested claim format", and
// id_credentials_temp_control-access_monitor.md).
const (
	ClaimAWSTags           = "https://aws.amazon.com/tags"
	ClaimAWSSourceIdentity = "https://aws.amazon.com/source_identity"

	// awsClaimPrefix covers both claims above and the flattened tag format
	// ("https://aws.amazon.com/tags/principal_tags/<key>").
	awsClaimPrefix = "https://aws.amazon.com/"
)

// BackgroundSubject is the sub of a token minted for the reaper. No principal
// can have it: a principal's sub always starts with "p_". An IAM trust policy
// tells the two apart with the "<issuer host and path>:sub" condition key.
const BackgroundSubject = "background"

// The STS limits on session tags (docs/architecture.zh.md §5.7).
const (
	maxSessionTags   = 50
	maxTagKeyLen     = 128
	maxTagValueLen   = 256
	derivedIDBytes   = 16
	subjectPrefix    = "p_"
	actorPrefix      = "a_"
	discoverySuffix  = "/.well-known/openid-configuration"
	jwksSuffix       = "/jwks.json"
	defaultIssuerDir = "/relay"
)

// SetEncoding is how a set-valued attribute is written into a claim.
type SetEncoding int

const (
	// SetArray writes a JSON array of strings. The default.
	SetArray SetEncoding = iota
	// SetSpace writes one string, values joined by a space.
	SetSpace
	// SetComma writes one string, values joined by a comma.
	SetComma
)

// reserved are the claims the relay sets itself. An attribute with one of
// these names, or in the AWS claim namespace, is refused.
var reserved = map[string]bool{
	"iss": true, "aud": true, "sub": true, "act": true, "scope": true,
	"iat": true, "exp": true, "nbf": true, "jti": true,
}

// Reserved reports whether name is a claim an attribute may not use.
func Reserved(name string) bool {
	return reserved[name] || strings.HasPrefix(name, awsClaimPrefix)
}

// Relay mints relay tokens. It implements core.Relay.
type Relay struct {
	signer  Signer
	issuer  string
	maxTTL  time.Duration
	now     func() time.Time
	refused map[string]bool
	sets    map[string]SetEncoding
	header  string
}

var _ core.Relay = (*Relay)(nil)

// Option adjusts a Relay.
type Option func(*Relay)

// WithClock replaces the clock. For tests.
func WithClock(now func() time.Time) Option {
	return func(r *Relay) { r.now = now }
}

// WithSetEncoding selects how set-valued attributes are encoded in tokens for
// one hop audience. Without it they are JSON arrays.
//
// Measured on 2026-12-16 (architecture §12 item 5): AgentCore Gateway Policy
// exposes every top-level claim as a principal tag, and its Cedar schema types
// every tag as a String: a string claim is its value, an object claim (act) is
// its JSON text, and a rule can only compare or `like`-match a tag, never test
// set membership. So a set a Policy must read is best sent as one string:
// SetSpace or SetComma, which a toolset selects with set_encoding. How the
// gateway renders a JSON array claim was not observed (no mapped issuer
// emits one yet).
func WithSetEncoding(audience string, enc SetEncoding) Option {
	return func(r *Relay) { r.sets[normalize(audience)] = enc }
}

// New returns a relay that signs with signer. The issuer is relay.issuer, or
// <server.public_url>/relay.
func New(_ context.Context, cfg *config.Config, signer Signer, opts ...Option) (*Relay, error) {
	if cfg == nil || signer == nil {
		return nil, errors.New("relay: a configuration and a signer are required")
	}

	issuer := strings.TrimRight(cfg.Relay.Issuer, "/")
	if issuer == "" {
		issuer = strings.TrimRight(cfg.Server.PublicURL, "/") + defaultIssuerDir
	}

	u, err := url.Parse(issuer)
	if err != nil || u.Scheme == "" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("relay: issuer %q is not an absolute URL without query or fragment", issuer)
	}

	ttl := cfg.Relay.MaxTTL.Or(MaxTTL)
	if ttl <= 0 || ttl > MaxTTL {
		return nil, fmt.Errorf("relay: max_ttl must be positive and at most %s", MaxTTL)
	}

	alg := signer.Algorithm()
	if alg != AlgRS256 && alg != AlgES256 {
		return nil, fmt.Errorf("relay: unsupported algorithm %q", alg)
	}

	header, err := json.Marshal(map[string]string{"alg": alg, "kid": signer.KeyID(), "typ": "JWT"})
	if err != nil {
		return nil, fmt.Errorf("relay: encode header: %w", err)
	}

	r := &Relay{
		signer: signer,
		issuer: issuer,
		maxTTL: ttl,
		now:    time.Now,
		// A relay token must never be usable where an inbound access token
		// is: not at agentbox itself, not at any audience an issuer's tokens
		// are accepted for.
		refused: map[string]bool{
			normalize(cfg.Server.PublicURL): true,
			normalize(issuer):               true,
		},
		sets:   map[string]SetEncoding{},
		header: base64.RawURLEncoding.EncodeToString(header),
	}

	for i := range cfg.Issuers {
		if aud := cfg.Issuers[i].Audience; aud != "" {
			r.refused[normalize(aud)] = true
		}
	}

	// The encoding a toolset's gateway asks for; an option given by the
	// caller wins.
	for i := range cfg.Toolsets {
		switch cfg.Toolsets[i].SetEncoding {
		case config.SetEncodingSpace:
			r.sets[normalize(cfg.Toolsets[i].Audience)] = SetSpace
		case config.SetEncodingComma:
			r.sets[normalize(cfg.Toolsets[i].Audience)] = SetComma
		}
	}

	for _, opt := range opts {
		opt(r)
	}

	return r, nil
}

// Issuer is the iss of every relay token and the base of the published
// documents.
func (r *Relay) Issuer() string { return r.issuer }

// Token implements core.Relay: a token for one hop that verifies JWTs itself.
func (r *Relay) Token(ctx context.Context, p *core.Principal, hop core.Hop) (string, time.Time, error) {
	if p == nil {
		return "", time.Time{}, core.Unauthenticated("no verified access token")
	}

	aud := hop.Audience
	if aud == "" || r.refused[normalize(aud)] {
		return "", time.Time{}, core.Internal(fmt.Errorf("relay: audience %q is not a downstream hop", aud))
	}

	if normalize(aud) == STSAudience {
		// Only STSToken mints for STS: it alone sets the AWS claims.
		return "", time.Time{}, core.Internal(errors.New("relay: a hop token cannot be addressed to STS"))
	}

	claims := map[string]any{}

	for _, name := range hop.Attributes {
		if Reserved(name) {
			return "", time.Time{}, core.Internal(fmt.Errorf("relay: attribute %q is a reserved claim", name))
		}

		attr, ok := p.Attributes[name]
		if !ok {
			// Only attributes mapped for the principal's issuer exist.
			continue
		}

		claims[name] = r.encode(aud, attr)
	}

	if len(hop.Scopes) > 0 {
		claims["scope"] = strings.Join(hop.Scopes, " ")
	}

	return r.mint(ctx, p, aud, claims)
}

// STSToken mints the token awscreds exchanges at sts:AssumeRoleWithWebIdentity
// for a session of this principal. The session tags are p.AWSTags; the source
// identity is the caller's digest of the owner key.
//
// UNVERIFIED (architecture §12 item 1): that STS accepts this token (signing
// algorithm, tag claim shape, source identity) in the target account.
func (r *Relay) STSToken(ctx context.Context, p *core.Principal, sourceIdentity string) (string, time.Time, error) {
	if p == nil {
		return "", time.Time{}, core.Unauthenticated("no verified access token")
	}

	claims, err := stsClaims(p.AWSTags, sourceIdentity)
	if err != nil {
		return "", time.Time{}, core.Internal(err)
	}

	return r.mint(ctx, p, STSAudience, claims)
}

// BackgroundSTSToken mints the token the reaper exchanges for a session on the
// maintenance role. There is no request and no principal behind it: sub is
// BackgroundSubject, and the source identity names the owner of the resource
// being cleaned up. It carries no session tags, so it cannot satisfy a tag
// condition written for a principal's session.
func (r *Relay) BackgroundSTSToken(ctx context.Context, sourceIdentity string) (string, time.Time, error) {
	claims, err := stsClaims(nil, sourceIdentity)
	if err != nil {
		return "", time.Time{}, core.Internal(err)
	}

	now := r.now()
	claims["sub"] = BackgroundSubject

	return r.sign(ctx, STSAudience, claims, now, now.Add(r.maxTTL))
}

// stsClaims builds the two AWS claims in the documented nested format. Each
// tag value is written as a one-element array, as in the example of the saved
// IAM page. Tags are not marked transitive: sessions are never role-chained.
func stsClaims(tags map[string]string, sourceIdentity string) (map[string]any, error) {
	if sourceIdentity == "" {
		return nil, errors.New("relay: a source identity is required")
	}

	claims := map[string]any{ClaimAWSSourceIdentity: sourceIdentity}

	if len(tags) == 0 {
		return claims, nil
	}

	if len(tags) > maxSessionTags {
		return nil, fmt.Errorf("relay: %d session tags, at most %d", len(tags), maxSessionTags)
	}

	principalTags := make(map[string][]string, len(tags))

	for k, v := range tags {
		if k == "" || len(k) > maxTagKeyLen || len(v) > maxTagValueLen {
			return nil, fmt.Errorf("relay: session tag %q is outside the STS length limits", k)
		}

		principalTags[k] = []string{v}
	}

	claims[ClaimAWSTags] = map[string]any{"principal_tags": principalTags}

	return claims, nil
}

// mint adds the identity of p for audience to claims and signs.
func (r *Relay) mint(
	ctx context.Context, p *core.Principal, audience string, claims map[string]any,
) (string, time.Time, error) {
	now := r.now()
	if p.Expired(now) {
		// No new downstream call once the access token is over.
		return "", time.Time{}, core.Unauthenticated("access token expired")
	}

	exp := now.Add(r.maxTTL)
	if p.ExpiresAt.Before(exp) {
		exp = p.ExpiresAt
	}

	claims["sub"] = subjectFor(p, audience)

	if p.Kind == core.KindDelegated && p.Actor != "" {
		claims["act"] = map[string]string{"sub": actorFor(p, audience)}
	}

	return r.sign(ctx, audience, claims, now, exp)
}

// sign sets the registered claims and produces the compact JWS.
func (r *Relay) sign(
	ctx context.Context, audience string, claims map[string]any, now, exp time.Time,
) (string, time.Time, error) {
	// exp is a whole second not after the real expiry.
	exp = exp.Truncate(time.Second)
	if !exp.After(now) {
		return "", time.Time{}, core.Unauthenticated("access token expired")
	}

	claims["iss"] = r.issuer
	claims["aud"] = audience
	claims["iat"] = now.Unix()
	claims["exp"] = exp.Unix()
	claims["jti"] = core.NewID()

	payload, err := json.Marshal(claims)
	if err != nil {
		return "", time.Time{}, core.Internal(fmt.Errorf("relay: encode claims: %w", err))
	}

	input := r.header + "." + base64.RawURLEncoding.EncodeToString(payload)

	sig, err := r.signer.Sign(ctx, []byte(input))
	if err != nil {
		return "", time.Time{}, core.Unavailable("signing is unavailable", time.Second, err)
	}

	return input + "." + base64.RawURLEncoding.EncodeToString(sig), exp, nil
}

func (r *Relay) encode(audience string, a core.Attr) any {
	if !a.IsSet {
		return a.String
	}

	switch r.sets[normalize(audience)] {
	case SetSpace:
		return strings.Join(a.Set, " ")
	case SetComma:
		return strings.Join(a.Set, ",")
	case SetArray:
	}

	if a.Set == nil {
		return []string{}
	}

	return a.Set
}

// subjectFor is the sub of p at one audience: a digest of the issuer, the
// partition, the subject and the audience. The raw subject never leaves
// agentbox, and two hops cannot correlate their subjects. A user and an agent
// acting for that user share it; act tells them apart. A workload has its own
// namespace.
func subjectFor(p *core.Principal, audience string) string {
	class := "user"
	if p.Kind == core.KindWorkload {
		class = "workload"
	}

	parts := make([]string, 0, len(p.Partition)+5)
	parts = append(parts, "agentbox/relay/sub", class, p.Issuer)
	parts = append(parts, p.Partition...)
	parts = append(parts, p.Subject, audience)

	return subjectPrefix + derive(parts...)
}

// actorFor is act.sub of a delegated principal at one audience.
func actorFor(p *core.Principal, audience string) string {
	parts := make([]string, 0, len(p.Partition)+4)
	parts = append(parts, "agentbox/relay/act", p.Issuer)
	parts = append(parts, p.Partition...)
	parts = append(parts, p.Actor, audience)

	return actorPrefix + derive(parts...)
}

// derive hashes the parts unambiguously: the number of parts and the length
// of each one are part of the input.
func derive(parts ...string) string {
	h := sha256.New()

	var n [8]byte

	binary.BigEndian.PutUint64(n[:], uint64(len(parts)))
	h.Write(n[:])

	for _, part := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		h.Write(n[:])
		h.Write([]byte(part))
	}

	return hex.EncodeToString(h.Sum(nil)[:derivedIDBytes])
}

// normalize makes audience comparison indifferent to a trailing slash.
func normalize(aud string) string {
	return strings.TrimRight(aud, "/")
}
