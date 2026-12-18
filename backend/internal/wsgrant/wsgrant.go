// Package wsgrant verifies workspace grants: the signed statement of a
// trusted caller product that the one box creation carrying a given access
// token may mount one EFS access point at /workspace
// (docs/architecture.zh.md §6.1).
//
// A grant is a compact JWS signed with ES256. Who may sign, with which keys,
// for which audience, and which file system a grant may name are the
// environment's configuration (workspace.grant_issuers, workspace.*); the
// grant contributes the access point and nothing else. It names nobody:
// there is no subject in it and none is looked for. The box belongs to the
// principal of the request's verified access token, as every box does.
//
// Verification, in order:
//
//  1. Three base64url segments; a header with alg ES256 and a kid. Every
//     other algorithm, "none" included, is refused before a key is touched.
//     jku, jwk and x5u are never read.
//  2. The issuer is picked by the unverified iss among the configured ones;
//     its keys come from its configured JWKS address; the signature is
//     verified with the key of that kid (EC P-256 only).
//  3. iss and aud equal the configured ones, whole.
//  4. iat, nbf and exp are present integers; the grant is valid now within
//     the skew; exp - iat is not longer than allowed.
//  5. workspace is complete and is what the environment allows: type efs,
//     the configured file system, an access point ARN of that file system's
//     partition, region and account, /workspace, rw.
//  6. ath is the hash of the access token of this request, compared in
//     constant time.
//  7. Consume: the jti is remembered in the state store until the grant has
//     expired, and a second use is refused.
//
// Nothing of a grant is logged or put into an error: not the grant, not the
// token hash. The access point id and the jti are not secrets.
package wsgrant

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	// maxGrantBytes bounds a grant before anything is parsed.
	maxGrantBytes = 4096
	// replayPrefix is the prefix of the single-use keys in core.Store.
	replayPrefix = "wsgrant:jti:"
	modeRW       = "rw"
)

// Verifier implements core.WorkspaceGrants.
type Verifier struct {
	cfg   *config.Config
	store core.Store
	keys  *keyCache
	now   func() time.Time
}

var _ core.WorkspaceGrants = (*Verifier)(nil)

// Option adjusts a Verifier.
type Option func(*Verifier)

// WithClock replaces the clock. For tests.
func WithClock(now func() time.Time) Option {
	return func(v *Verifier) {
		v.now = now
		v.keys.now = now
	}
}

// WithHTTPClient replaces the client keys are fetched with. For tests.
func WithHTTPClient(c *http.Client) Option { return func(v *Verifier) { v.keys.client = c } }

// New returns the verifier of the environments of cfg. Keys are fetched at
// the first grant, not here: a signer that is down does not stop agentbox.
func New(cfg *config.Config, store core.Store, opts ...Option) *Verifier {
	v := &Verifier{cfg: cfg, store: store, keys: newKeyCache(), now: time.Now}

	for _, opt := range opts {
		opt(v)
	}

	return v
}

func refuse(code core.Code, word, detail string) *core.Error {
	return core.WorkspaceRefusal(code, word, detail)
}

func invalid(detail string) *core.Error {
	return refuse(core.CodeInvalid, core.WorkspaceGrantInvalid, detail)
}

func denied(word, detail string) *core.Error { return refuse(core.CodeForbidden, word, detail) }

// segment is one part of a compact JWS: base64url without padding.
var segment = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// accessPoint is the resource part of an access point ARN.
var accessPoint = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)

// payload is what a grant holds. Pointers tell a missing claim from a zero
// one; json.Number tells an integer from a string.
type payload struct {
	Issuer    *string          `json:"iss"`
	Audience  json.RawMessage  `json:"aud"`
	IssuedAt  *json.Number     `json:"iat"`
	NotBefore *json.Number     `json:"nbf"`
	Expires   *json.Number     `json:"exp"`
	ID        *string          `json:"jti"`
	TokenHash *string          `json:"ath"`
	Workspace *workspaceClaims `json:"workspace"`
}

type workspaceClaims struct {
	Type        *string `json:"type"`
	FileSystem  *string `json:"file_system_id"`
	AccessPoint *string `json:"access_point_arn"`
	MountPath   *string `json:"mount_path"`
	Mode        *string `json:"mode"`
}

// Verify implements core.WorkspaceGrants.
func (v *Verifier) Verify(ctx context.Context, environment, grant, tokenHash string) (*core.WorkspaceGrant, error) {
	env, ok := v.cfg.Environment(environment)
	if !ok || !env.Workspace.Enabled {
		return nil, refuse(core.CodeUnsupported, core.WorkspaceNotEnabled,
			"this environment has no workspace; create the box without a grant")
	}

	ws := &env.Workspace

	// Step 1.
	if len(grant) > maxGrantBytes {
		return nil, invalid("the grant is too long")
	}

	parts := strings.Split(grant, ".")
	if len(parts) != 3 || !segment.MatchString(parts[0]) || !segment.MatchString(parts[1]) ||
		!segment.MatchString(parts[2]) {
		return nil, invalid("the grant is not a compact JWS")
	}

	sig, err := jose.ParseSignedCompact(grant, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil || len(sig.Signatures) != 1 {
		return nil, invalid("the grant is not a JWS signed with ES256")
	}

	header := sig.Signatures[0].Protected
	if header.Algorithm != string(jose.ES256) || header.KeyID == "" {
		return nil, invalid("the grant's header needs alg ES256 and a kid")
	}

	// Step 2. The unverified payload is read for one purpose: to pick the
	// configured issuer whose keys must verify the grant.
	var unverified struct {
		Issuer string `json:"iss"`
	}

	if json.Unmarshal(sig.UnsafePayloadWithoutVerification(), &unverified) != nil {
		return nil, invalid("the grant's payload is not a JSON object")
	}

	issuer, ok := issuerOf(ws, unverified.Issuer)
	if !ok {
		return nil, denied(core.WorkspaceGrantAudience, "the grant's issuer is not one this environment trusts")
	}

	key, err := v.keys.key(ctx, issuer.JWKSURI, header.KeyID)
	if err != nil {
		if errors.Is(err, errKeysUnavailable) {
			return nil, &core.Error{
				Code:       core.CodeUnavailable,
				Message:    core.WorkspaceGrantKeys + ": the keys of the grant's issuer cannot be obtained; retry later",
				RetryAfter: 5 * time.Second,
				Cause:      err,
			}
		}

		return nil, invalid("the grant is signed with a key its issuer does not publish")
	}

	raw, err := sig.Verify(key)
	if err != nil {
		return nil, invalid("the grant's signature does not verify")
	}

	var c payload

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	if dec.Decode(&c) != nil {
		return nil, invalid("the grant's claims have the wrong form")
	}

	// Step 3.
	var audience string

	if c.Issuer == nil || *c.Issuer != issuer.Issuer ||
		json.Unmarshal(c.Audience, &audience) != nil || audience != issuer.Audience {
		return nil, denied(core.WorkspaceGrantAudience, "the grant was not issued for this service")
	}

	// Step 4.
	exp, err := v.checkTimes(ws, &c)
	if err != nil {
		return nil, err
	}

	// Step 5.
	g, err := checkWorkspace(ws, c.Workspace)
	if err != nil {
		return nil, err
	}

	// Step 6.
	if c.TokenHash == nil || tokenHash == "" ||
		subtle.ConstantTimeCompare([]byte(*c.TokenHash), []byte(tokenHash)) != 1 {
		return nil, denied(core.WorkspaceGrantBinding, "the grant was not issued for the access token of this request")
	}

	if c.ID == nil || *c.ID == "" || len(*c.ID) > 256 {
		return nil, invalid("the grant has no jti")
	}

	sum := sha256.Sum256([]byte(issuer.Issuer + "\x00" + *c.ID))
	g.ReplayKey = replayPrefix + hex.EncodeToString(sum[:])
	g.ExpiresAt = exp
	g.Holder = core.NewID()

	return g, nil
}

func issuerOf(ws *config.WorkspaceEnv, iss string) (*config.GrantIssuer, bool) {
	for i := range ws.GrantIssuers {
		if iss != "" && ws.GrantIssuers[i].Issuer == iss {
			return &ws.GrantIssuers[i], true
		}
	}

	return nil, false
}

func seconds(n *json.Number) (time.Time, bool) {
	if n == nil {
		return time.Time{}, false
	}

	// An integer only: 1.5 and "1" are not NumericDates of a grant.
	s, err := n.Int64()
	if err != nil || s <= 0 {
		return time.Time{}, false
	}

	return time.Unix(s, 0), true
}

func (v *Verifier) checkTimes(ws *config.WorkspaceEnv, c *payload) (time.Time, error) {
	expired := func(detail string) (time.Time, error) {
		return time.Time{}, denied(core.WorkspaceGrantExpired, detail)
	}

	iat, ok1 := seconds(c.IssuedAt)
	nbf, ok2 := seconds(c.NotBefore)
	exp, ok3 := seconds(c.Expires)

	if !ok1 || !ok2 || !ok3 {
		return expired("the grant needs iat, nbf and exp as integers")
	}

	now := v.now()
	skew := ws.GrantSkew.Or(config.DefaultWorkspaceGrantSkew)

	switch {
	case exp.Sub(iat) > ws.GrantMaxLifetime.Or(config.DefaultWorkspaceGrantLifetime) || !exp.After(iat):
		return expired("the grant lives longer than this service accepts")
	case !now.Add(-skew).Before(exp):
		return expired("the grant has expired")
	case now.Add(skew).Before(nbf) || now.Add(skew).Before(iat):
		return expired("the grant is not valid yet")
	}

	return exp, nil
}

func checkWorkspace(ws *config.WorkspaceEnv, w *workspaceClaims) (*core.WorkspaceGrant, error) {
	scope := func(detail string) (*core.WorkspaceGrant, error) {
		return nil, denied(core.WorkspaceGrantScope, detail)
	}

	if w == nil || w.Type == nil || w.FileSystem == nil || w.AccessPoint == nil || w.MountPath == nil || w.Mode == nil {
		return scope("the grant names no complete workspace")
	}

	switch {
	case *w.Type != config.WorkspaceEFS:
		return scope("the grant's workspace type is not supported")
	case *w.Mode != modeRW:
		return scope("the grant's workspace mode is not supported")
	case *w.MountPath != config.WorkspaceMountPath || *w.MountPath != ws.MountPath:
		return scope("the grant's mount path is not the environment's")
	case *w.FileSystem != ws.FileSystemID:
		return scope("the grant's file system is not the environment's")
	}

	id, ok := strings.CutPrefix(*w.AccessPoint, ws.AccessPointPrefix())
	if !ok || !accessPoint.MatchString(id) {
		return scope("the grant's access point is not one of the environment's file system")
	}

	return &core.WorkspaceGrant{
		Type:           config.WorkspaceEFS,
		Mode:           modeRW,
		MountPath:      ws.MountPath,
		FileSystemID:   ws.FileSystemID,
		Region:         ws.Region,
		AccessPointARN: *w.AccessPoint,
	}, nil
}

// Consume implements core.WorkspaceGrants. The single use is a lease in the
// state store under a digest of the issuer and the jti: taken by this
// verification, it is free again only when the grant has expired.
func (v *Verifier) Consume(ctx context.Context, g *core.WorkspaceGrant) error {
	skew := config.DefaultWorkspaceGrantSkew
	ttl := max(g.ExpiresAt.Add(skew).Sub(v.now()), time.Second)

	got, err := v.store.AcquireLease(ctx, g.ReplayKey, g.Holder, ttl)
	if err != nil {
		// Fail closed: without the store a replay cannot be told.
		return core.Unavailable("state store unavailable", time.Second, err)
	}

	if !got {
		return denied(core.WorkspaceGrantReplayed, "the grant was already used")
	}

	return nil
}

// Restore implements core.WorkspaceGrants.
func (v *Verifier) Restore(ctx context.Context, g *core.WorkspaceGrant) {
	_ = v.store.ReleaseLease(ctx, g.ReplayKey, g.Holder)
}

// usableKey accepts an EC P-256 public key and nothing else.
func usableKey(k *jose.JSONWebKey) (*ecdsa.PublicKey, bool) {
	pub, ok := k.Key.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, false
	}

	if k.Use != "" && k.Use != "sig" {
		return nil, false
	}

	if k.Algorithm != "" && k.Algorithm != string(jose.ES256) {
		return nil, false
	}

	return pub, true
}
