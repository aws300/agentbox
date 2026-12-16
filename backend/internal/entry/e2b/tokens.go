package e2b

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// Data plane constants: what the SDK sends to a sandbox host (DataPlane).
const (
	// EnvdPort is the port the SDK addresses envd on:
	// https://49983-<sandbox id>.<domain>
	// (reference/sources/e2b/js-sdk/sandbox_index.ts, envdPort, and
	// connectionConfig.ts, getHost). The port proxy maps it to the
	// environment's daemon port.
	EnvdPort = 49983
	// HeaderAccessToken carries the envd access token on every data plane
	// request (reference/sources/e2b/js-sdk/sandbox_index.ts, rpcFetch).
	HeaderAccessToken = "X-Access-Token"
	// HeaderTrafficToken carries the traffic access token to a port of a
	// sandbox whose public traffic is restricted
	// (reference/notes/05-e2b-ecosystem-report.md, "Secured access", from
	// docs.e2b.dev/network/restrict-public-access).
	HeaderTrafficToken = "e2b-traffic-access-token"
)

// Purpose is what a data plane token may be used for. A token of one purpose
// is never accepted for the other: a traffic token handed to a web preview
// cannot run commands.
type Purpose string

const (
	// PurposeEnvd is the envd access token: commands, files, terminals on
	// EnvdPort.
	PurposeEnvd Purpose = "envd"
	// PurposeTraffic is the traffic access token: the ports the environment
	// declares, other than envd.
	PurposeTraffic Purpose = "traffic"
)

// Grant is what a valid data plane token proves: the sandbox it is bound to
// and the principal that obtained it at create or connect. The principal is
// the one identity and policy were checked for; the port proxy acts for it
// (core.WithPrincipal) and so can make no downstream call after its access
// token expires, which is also when the grant ends.
type Grant struct {
	SandboxID string          `json:"sandbox_id"`
	Purpose   Purpose         `json:"purpose"`
	Principal *core.Principal `json:"principal"`
	IssuedAt  time.Time       `json:"issued_at"`
}

// Tokens issues and checks the per-sandbox data plane tokens
// (docs/architecture.zh.md §8.1, "E2B 兼容层的每沙箱令牌";
// docs/e2b-compat-evaluation.zh.md §7.2). A token is 256 random bits; the
// store holds only its digest, so the store's contents cannot be replayed.
//
// The SDK also signs download and upload URLs with the envd access token
// (reference/sources/e2b/js-sdk/sandbox_index.ts, signedFileUrl). Checking
// such a signature needs the token itself, which agentbox does not keep;
// signed file URLs are outside the subset.
type Tokens struct {
	cfg   *config.Config
	store core.Store
	now   func() time.Time
}

// NewTokens returns the token service over store. The port proxy builds one
// with the same store as the handler to check tokens.
func NewTokens(cfg *config.Config, store core.Store) *Tokens {
	return &Tokens{cfg: cfg, store: store, now: time.Now}
}

// minTokenLife is the shortest validity worth issuing.
const minTokenLife = 5 * time.Second

func tokenKey(p Purpose, token string) string {
	sum := sha256.Sum256([]byte("agentbox/e2b/" + string(p) + "\x00" + token))

	return "e2b:token:" + hex.EncodeToString(sum[:])
}

// issue mints a token of purpose for the sandbox. It is valid until the
// earlier of the sandbox's end and the principal's token expiry.
func (t *Tokens) issue(ctx context.Context, p *core.Principal, purpose Purpose, sandboxID string,
	sandboxEnd time.Time,
) (string, error) {
	now := t.now()

	end := p.ExpiresAt
	if !sandboxEnd.IsZero() && sandboxEnd.Before(end) {
		end = sandboxEnd
	}

	ttl := end.Sub(now)
	if ttl < minTokenLife {
		return "", core.Unauthenticated("the access token expires too soon to connect a sandbox")
	}

	token := core.NewID() + core.NewID()

	raw, err := json.Marshal(Grant{SandboxID: sandboxID, Purpose: purpose, Principal: p, IssuedAt: now})
	if err != nil {
		return "", core.Internal(fmt.Errorf("e2b: encode grant: %w", err))
	}

	err = t.store.PutOnce(ctx, tokenKey(purpose, token), raw, ttl)
	if err != nil {
		return "", fmt.Errorf("e2b: store token: %w", err)
	}

	return token, nil
}

// Verify checks a data plane token presented for sandboxID and returns its
// grant. It fails with Unauthenticated for a missing, unknown, expired or
// misdirected token, for a token of another purpose, and when the layer is
// now off for the principal's issuer. A token that is good for a sandbox
// that is no longer running fails with NotFound: only the holder of a real
// token learns that the sandbox ended, which is what the SDKs ask the data
// plane. It fails closed (Unavailable) when the store cannot be reached.
//
// The data plane (DataPlane) calls it for every request to a sandbox host:
// with PurposeEnvd for EnvdPort and HeaderAccessToken, with PurposeTraffic
// for any other port and HeaderTrafficToken.
func (t *Tokens) Verify(ctx context.Context, purpose Purpose, sandboxID, token string) (*Grant, error) {
	bad := core.Unauthenticated("invalid sandbox access token")

	if token == "" || sandboxID == "" || !t.cfg.E2B.Enabled {
		return nil, bad
	}

	raw, err := t.store.PeekOnce(ctx, tokenKey(purpose, token))
	if core.IsCode(err, core.CodeNotFound) {
		return nil, bad
	}

	if err != nil {
		return nil, fmt.Errorf("e2b: read token: %w", err)
	}

	var g Grant

	err = json.Unmarshal(raw, &g)
	if err != nil || g.Principal == nil || g.Purpose != purpose || g.SandboxID != sandboxID {
		return nil, bad
	}

	if g.Principal.Expired(t.now()) || !t.cfg.E2B.IssuerAllowed(g.Principal.IssuerName) {
		return nil, bad
	}

	gone := core.NotFound("sandbox")

	rec, err := t.store.Get(ctx, g.Principal.OwnerKey, core.RecordBox, sandboxID)
	if core.IsCode(err, core.CodeNotFound) {
		return nil, gone
	}

	if err != nil {
		return nil, fmt.Errorf("e2b: read sandbox: %w", err)
	}

	if rec.State != core.StateReady || (!rec.ExpiresAt.IsZero() && !t.now().Before(rec.ExpiresAt)) {
		return nil, gone
	}

	return &g, nil
}

// ParseHost splits a data plane host "<port>-<sandbox id>.<sandbox domain>"
// (reference/sources/e2b/js-sdk/connectionConfig.ts, getHost). It returns
// false for any host that is not exactly of that form under sandboxDomain.
func ParseHost(host, sandboxDomain string) (port int, sandboxID string, ok bool) {
	if h, _, found := strings.Cut(host, ":"); found {
		host = h
	}

	label, found := strings.CutSuffix(strings.ToLower(host), "."+strings.ToLower(sandboxDomain))
	if !found || sandboxDomain == "" || strings.Contains(label, ".") {
		return 0, "", false
	}

	p, id, found := strings.Cut(label, "-")
	if !found || id == "" {
		return 0, "", false
	}

	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != p {
		return 0, "", false
	}

	return n, id, true
}
