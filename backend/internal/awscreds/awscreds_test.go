package awscreds

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

const (
	dataRole  = "arn:aws:iam::111122223333:role/agentbox-data-plane"
	maintRole = "arn:aws:iam::111122223333:role/agentbox-maintenance"
	podKey    = "AKIAPODEXAMPLE"
)

// fakeTokens stands in for the relay.
type fakeTokens struct {
	mu   sync.Mutex
	err  error
	seen []string
}

func (f *fakeTokens) STSToken(_ context.Context, p *core.Principal, src string) (string, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.seen = append(f.seen, "principal:"+src)

	return "sts-token-" + p.OwnerKey, time.Time{}, f.err
}

func (f *fakeTokens) BackgroundSTSToken(_ context.Context, src string) (string, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.seen = append(f.seen, "background:"+src)

	return "sts-token-background", time.Time{}, f.err
}

// fakeSTS issues numbered credentials and records the requests.
type fakeSTS struct {
	mu       sync.Mutex
	n        int
	err      error
	lifetime time.Duration
	now      func() time.Time
	block    chan struct{}
	web      []*sts.AssumeRoleWithWebIdentityInput
	assume   []*sts.AssumeRoleInput
}

func (f *fakeSTS) issue() (*ststypes.Credentials, error) {
	if f.block != nil {
		<-f.block
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.n++

	if f.err != nil {
		return nil, f.err
	}

	return &ststypes.Credentials{
		AccessKeyId:     aws.String("ASIA" + string(rune('0'+f.n))),
		SecretAccessKey: aws.String("secret"),
		SessionToken:    aws.String("session"),
		Expiration:      aws.Time(f.now().Add(f.lifetime)),
	}, nil
}

func (f *fakeSTS) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.n
}

func (f *fakeSTS) AssumeRoleWithWebIdentity(
	_ context.Context, in *sts.AssumeRoleWithWebIdentityInput, _ ...func(*sts.Options),
) (*sts.AssumeRoleWithWebIdentityOutput, error) {
	f.mu.Lock()
	f.web = append(f.web, in)
	f.mu.Unlock()

	creds, err := f.issue()
	if err != nil {
		return nil, err
	}

	return &sts.AssumeRoleWithWebIdentityOutput{Credentials: creds}, nil
}

func (f *fakeSTS) AssumeRole(
	_ context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options),
) (*sts.AssumeRoleOutput, error) {
	f.mu.Lock()
	f.assume = append(f.assume, in)
	f.mu.Unlock()

	creds, err := f.issue()
	if err != nil {
		return nil, err
	}

	return &sts.AssumeRoleOutput{Credentials: creds}, nil
}

type fixture struct {
	s      *Sessions
	sts    *fakeSTS
	tokens *fakeTokens
	audit  *coretest.Auditor
	clock  *atomic.Int64 // seconds added to the base time
	base   time.Time
}

func (f *fixture) now() time.Time {
	return f.base.Add(time.Duration(f.clock.Load()) * time.Second)
}

func (f *fixture) advance(d time.Duration) { f.clock.Add(int64(d / time.Second)) }

func (f *fixture) principal(owner string) *core.Principal {
	p := coretest.Principal(owner)
	p.ExpiresAt = f.now().Add(time.Hour)

	return p
}

func newFixture(t *testing.T, mode string, opts ...Option) *fixture {
	t.Helper()

	f := &fixture{
		tokens: &fakeTokens{}, audit: &coretest.Auditor{}, clock: &atomic.Int64{},
		base: time.Unix(1_800_000_000, 0),
	}
	f.sts = &fakeSTS{lifetime: 15 * time.Minute, now: f.now}

	cfg := &config.Config{AWS: config.AWS{
		Region: "us-west-2", DataPlaneRoleARN: dataRole, MaintenanceRoleARN: maintRole, CredentialMode: mode,
	}}

	ambient := aws.Config{Region: "us-west-2", Credentials: aws.CredentialsProviderFunc(
		func(context.Context) (aws.Credentials, error) { return aws.Credentials{AccessKeyID: podKey}, nil })}

	opts = append([]Option{WithSTS(f.sts), WithClock(f.now), WithAmbientConfig(ambient)}, opts...)

	s, err := New(context.Background(), cfg, f.tokens, f.audit, opts...)
	if err != nil {
		t.Fatal(err)
	}

	f.s = s

	return f
}

// keyOf retrieves the access key id the config would sign with.
func keyOf(t *testing.T, cfg aws.Config) string {
	t.Helper()

	creds, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	return creds.AccessKeyID
}

func TestWebIdentityExchange(t *testing.T) {
	t.Parallel()

	f := newFixture(t, "")
	p := f.principal("alice")
	ctx := coretest.Ctx(p)

	cfg, err := f.s.Config(ctx, p)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Region != "us-west-2" || f.s.Region() != "us-west-2" || keyOf(t, cfg) != "ASIA1" {
		t.Errorf("config: region %q key %q", cfg.Region, keyOf(t, cfg))
	}

	in := f.sts.web[0]
	src := f.s.SourceIdentity(p)

	if *in.RoleArn != dataRole || *in.WebIdentityToken != "sts-token-"+p.OwnerKey || *in.DurationSeconds != 900 ||
		in.Policy != nil {
		t.Errorf("request: %+v", in)
	}

	if name := *in.RoleSessionName; len(name) < 2 || len(name) > 64 || strings.Contains(name, "alice") {
		t.Errorf("session name %q", name)
	}

	// The tags and the source identity travel in the token.
	if len(f.tokens.seen) != 1 || f.tokens.seen[0] != "principal:"+src {
		t.Errorf("token requests: %v", f.tokens.seen)
	}

	evs := f.audit.All()
	if len(evs) != 1 {
		t.Fatalf("%d audit events", len(evs))
	}

	ev := evs[0]
	if ev.AWSTarget != dataRole || ev.SourceIdentity != src || ev.Outcome != core.OutcomeOK ||
		ev.Principal != p || ev.RequestID != "req-test" || ev.Action != ActionAssumeRole || ev.Background {
		t.Errorf("audit: %+v", ev)
	}
}

func TestSourceIdentity(t *testing.T) {
	t.Parallel()

	f := newFixture(t, "")
	a, b := f.s.SourceIdentity(f.principal("alice")), f.s.SourceIdentity(f.principal("bob"))

	if a == b || a != f.s.SourceIdentity(f.principal("alice")) {
		t.Error("source identity is not a function of the owner key")
	}

	for _, v := range []string{a, backgroundSourceIdentity("owner-alice")} {
		if len(v) < 2 || len(v) > 256 || strings.HasPrefix(v, "aws:") || strings.Contains(v, "alice") {
			t.Errorf("source identity %q", v)
		}

		for _, c := range v {
			if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789_", c) {
				t.Errorf("source identity %q: character %q", v, c)
			}
		}
	}

	// The background identity names the same owner.
	if strings.TrimPrefix(a, "o_") != strings.TrimPrefix(backgroundSourceIdentity("owner-alice"), "bg_") {
		t.Error("the background source identity does not match the owner's")
	}
}

func TestCacheKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t, "")
	p := f.principal("alice")
	ctx := coretest.Ctx(p)

	get := func(p *core.Principal) string {
		t.Helper()

		cfg, err := f.s.Config(ctx, p)
		if err != nil {
			t.Fatal(err)
		}

		return keyOf(t, cfg)
	}

	first := get(p)

	// Same context: reused, also for a new token of the same owner.
	again := f.principal("alice")
	again.TokenID = "tok-2"

	if get(p) != first || get(again) != first || f.sts.calls() != 1 {
		t.Fatalf("a hit exchanged again: %d calls", f.sts.calls())
	}

	// Another owner with the same tags.
	if get(f.principal("bob")) == first {
		t.Error("two owners share a session")
	}

	// The same user through another agent is another owner key.
	other := f.principal("alice")
	other.Actor, other.OwnerKey = "agent-2", "owner-alice-agent-2"

	if get(other) == first {
		t.Error("two delegations share a session")
	}

	// Any change of the tags: value, added key, removed key.
	for _, tags := range []map[string]string{
		{"Project": "p2"}, {"Project": "p1", "Team": "x"}, {},
	} {
		q := f.principal("alice")
		q.AWSTags = tags

		if get(q) == first {
			t.Errorf("tags %v share a session with %v", tags, p.AWSTags)
		}
	}

	if f.sts.calls() != 6 {
		t.Errorf("%d exchanges, want 6", f.sts.calls())
	}

	// The remaining components, on the request itself.
	base := request{roleARN: dataRole, ownerKey: "o", sourceIdentity: "s", tags: map[string]string{"a": "b", "c": "d"}}
	variants := map[string]request{
		"role":            {roleARN: maintRole, ownerKey: "o", sourceIdentity: "s", tags: base.tags},
		"owner":           {roleARN: dataRole, ownerKey: "o2", sourceIdentity: "s", tags: base.tags},
		"source identity": {roleARN: dataRole, ownerKey: "o", sourceIdentity: "s2", tags: base.tags},
		"policy":          {roleARN: dataRole, ownerKey: "o", sourceIdentity: "s", tags: base.tags, policy: "{}"},
		"tag boundary":    {roleARN: dataRole, ownerKey: "o", sourceIdentity: "s", tags: map[string]string{"ab": "", "c": "d"}},
		"field boundary":  {roleARN: dataRole, ownerKey: "os", sourceIdentity: "", tags: base.tags},
	}

	for name, v := range variants {
		if v.key() == base.key() {
			t.Errorf("the cache key ignores the %s", name)
		}
	}

	same := request{roleARN: dataRole, ownerKey: "o", sourceIdentity: "s", tags: map[string]string{"c": "d", "a": "b"}}
	if same.key() != base.key() {
		t.Error("the cache key depends on map order")
	}
}

func TestSessionPolicy(t *testing.T) {
	t.Parallel()

	f := newFixture(t, "", WithSessionPolicy(`{"Version":"2012-10-17"}`))
	p := f.principal("alice")

	_, err := f.s.Config(coretest.Ctx(p), p)
	if err != nil {
		t.Fatal(err)
	}

	if in := f.sts.web[0]; in.Policy == nil || *in.Policy != `{"Version":"2012-10-17"}` {
		t.Errorf("policy not passed: %+v", in)
	}
}

func TestCacheExpiry(t *testing.T) {
	t.Parallel()

	f := newFixture(t, "")
	p := f.principal("alice")
	ctx := coretest.Ctx(p)

	cfg, err := f.s.Config(ctx, p)
	if err != nil {
		t.Fatal(err)
	}

	creds, _ := cfg.Credentials.Retrieve(ctx)
	if want := f.now().Add(15*time.Minute - expiryMargin); !creds.CanExpire || !creds.Expires.Equal(want) {
		t.Errorf("expires %v, want %v", creds.Expires, want)
	}

	// Just before the margin: still served. After it: exchanged again, also
	// through a config handed out earlier.
	f.advance(13 * time.Minute)

	if keyOf(t, cfg) != "ASIA1" {
		t.Error("exchanged before expiry")
	}

	f.advance(2 * time.Minute)

	if keyOf(t, cfg) != "ASIA2" || f.sts.calls() != 2 {
		t.Errorf("not exchanged after expiry: %d calls", f.sts.calls())
	}

	// A long STS session is still reused for 15 minutes at most.
	f.sts.lifetime = 12 * time.Hour
	q := f.principal("bob")

	cfg, err = f.s.Config(ctx, q)
	if err != nil {
		t.Fatal(err)
	}

	creds, _ = cfg.Credentials.Retrieve(ctx)
	if !creds.Expires.Equal(f.now().Add(maxCacheLifetime)) {
		t.Errorf("expires %v", creds.Expires)
	}

	// The SDK never holds credentials past the access token.
	short := f.principal("bob")
	short.ExpiresAt = f.now().Add(2 * time.Minute)

	cfg, err = f.s.Config(ctx, short)
	if err != nil {
		t.Fatal(err)
	}

	creds, _ = cfg.Credentials.Retrieve(ctx)
	if !creds.Expires.Equal(short.ExpiresAt) {
		t.Errorf("expires %v, want the token expiry %v", creds.Expires, short.ExpiresAt)
	}

	// Credentials too short-lived to use are an error.
	f.sts.lifetime = 30 * time.Second

	_, err = f.s.Config(ctx, f.principal("carol"))
	if err == nil {
		t.Error("credentials inside the safety margin were served")
	}
}

func TestExpiredPrincipalRefusedWithWarmCache(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{config.CredentialWebIdentity, config.CredentialAssumeRole, config.CredentialAmbient} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t, mode)
			p := f.principal("alice")
			p.ExpiresAt = f.now().Add(time.Minute)
			ctx := coretest.Ctx(p)

			cfg, err := f.s.Config(ctx, p)
			if err != nil {
				t.Fatal(err)
			}

			f.advance(time.Minute)

			_, err = f.s.Config(ctx, p)
			if !core.IsCode(err, core.CodeUnauthenticated) {
				t.Errorf("Config after expiry: %v", err)
			}

			if mode == config.CredentialAmbient {
				return
			}

			// A config obtained while the token was valid stops working too.
			_, err = cfg.Credentials.Retrieve(ctx)
			if !core.IsCode(err, core.CodeUnauthenticated) {
				t.Errorf("Retrieve after expiry: %v", err)
			}

			// The cache is still warm for a valid token of the same owner.
			if _, err = f.s.Config(ctx, f.principal("alice")); err != nil || f.sts.calls() != 1 {
				t.Errorf("err %v, %d calls", err, f.sts.calls())
			}
		})
	}
}

func TestExchangeFailureDoesNotFallBack(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{config.CredentialWebIdentity, config.CredentialAssumeRole} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t, mode)
			f.sts.err = errors.New("AccessDenied")
			p := f.principal("alice")
			ctx := coretest.Ctx(p)

			cfg, err := f.s.Config(ctx, p)
			if !core.IsCode(err, core.CodeUnavailable) {
				t.Fatalf("err = %v", err)
			}

			if cfg.Credentials != nil {
				t.Error("a failed exchange returned credentials")
			}

			evs := f.audit.All()
			if len(evs) != 1 || evs[0].Outcome != core.OutcomeError || evs[0].AWSTarget != dataRole {
				t.Errorf("audit: %+v", evs)
			}

			// A failure is not cached: the next call exchanges again.
			f.sts.mu.Lock()
			f.sts.err = nil
			f.sts.mu.Unlock()

			cfg, err = f.s.Config(ctx, p)
			if err != nil || keyOf(t, cfg) == podKey || f.sts.calls() != 2 {
				t.Errorf("err %v, %d calls", err, f.sts.calls())
			}
		})
	}

	// A relay that cannot mint is a failure as well.
	f := newFixture(t, "")
	f.tokens.err = core.Unavailable("signing is unavailable", time.Second, nil)
	p := f.principal("alice")

	_, err := f.s.Config(coretest.Ctx(p), p)
	if !core.IsCode(err, core.CodeUnavailable) || f.sts.calls() != 0 {
		t.Errorf("err %v, %d STS calls", err, f.sts.calls())
	}
}

func TestAssumeRoleMode(t *testing.T) {
	t.Parallel()

	f := newFixture(t, config.CredentialAssumeRole)
	p := f.principal("alice")
	p.AWSTags = map[string]string{"Project": "p1", "Department": "eng"}

	_, err := f.s.Config(coretest.Ctx(p), p)
	if err != nil {
		t.Fatal(err)
	}

	if len(f.sts.web) != 0 || len(f.sts.assume) != 1 || len(f.tokens.seen) != 0 {
		t.Fatalf("calls: web %d assume %d tokens %d", len(f.sts.web), len(f.sts.assume), len(f.tokens.seen))
	}

	in := f.sts.assume[0]
	if *in.RoleArn != dataRole || *in.SourceIdentity != f.s.SourceIdentity(p) || *in.DurationSeconds != 900 ||
		len(in.TransitiveTagKeys) != 0 {
		t.Errorf("request: %+v", in)
	}

	if len(in.Tags) != 2 || *in.Tags[0].Key != "Department" || *in.Tags[0].Value != "eng" ||
		*in.Tags[1].Key != "Project" || *in.Tags[1].Value != "p1" {
		t.Errorf("tags: %+v", in.Tags)
	}
}

func TestMaintenance(t *testing.T) {
	t.Parallel()

	f := newFixture(t, "")
	ctx := context.Background()

	cfg, err := f.s.Maintenance(ctx, "owner-alice")
	if err != nil {
		t.Fatal(err)
	}

	src := backgroundSourceIdentity("owner-alice")
	in := f.sts.web[0]

	if keyOf(t, cfg) != "ASIA1" || *in.RoleArn != maintRole || *in.WebIdentityToken != "sts-token-background" ||
		f.tokens.seen[0] != "background:"+src {
		t.Errorf("request: %+v, tokens %v", in, f.tokens.seen)
	}

	ev := f.audit.All()[0]
	if !ev.Background || ev.Principal != nil || ev.OwnerKey != "owner-alice" || ev.AWSTarget != maintRole ||
		ev.SourceIdentity != src {
		t.Errorf("audit: %+v", ev)
	}

	// Reused per owner, never shared with the owner's own data plane session.
	_, _ = f.s.Maintenance(ctx, "owner-alice")
	_, _ = f.s.Maintenance(ctx, "owner-bob")

	p := f.principal("alice")

	_, err = f.s.Config(coretest.Ctx(p), p)
	if err != nil || f.sts.calls() != 3 {
		t.Errorf("err %v, %d calls, want 3", err, f.sts.calls())
	}

	// assume_role mode passes the background source identity itself.
	g := newFixture(t, config.CredentialAssumeRole)

	_, err = g.s.Maintenance(ctx, "owner-alice")
	if err != nil {
		t.Fatal(err)
	}

	if in := g.sts.assume[0]; *in.RoleArn != maintRole || *in.SourceIdentity != src || len(in.Tags) != 0 {
		t.Errorf("request: %+v", in)
	}

	// ambient mode: the default chain.
	h := newFixture(t, config.CredentialAmbient)

	cfg, err = h.s.Maintenance(ctx, "owner-alice")
	if err != nil || keyOf(t, cfg) != podKey || h.sts.calls() != 0 {
		t.Errorf("ambient: err %v", err)
	}

	_, err = f.s.Maintenance(ctx, "")
	if err == nil {
		t.Error("maintenance without an owner key")
	}
}

func TestAmbient(t *testing.T) {
	t.Parallel()

	f := newFixture(t, config.CredentialAmbient)
	p := f.principal("alice")

	cfg, err := f.s.Config(coretest.Ctx(p), p)
	if err != nil || keyOf(t, cfg) != podKey || f.sts.calls() != 0 || len(f.audit.All()) != 0 {
		t.Errorf("ambient: err %v, %d calls", err, f.sts.calls())
	}
}

func TestSingleflight(t *testing.T) {
	t.Parallel()

	f := newFixture(t, "")
	f.sts.block = make(chan struct{})

	const callers = 20

	var wg sync.WaitGroup

	keys := make([]string, callers)

	for i := range callers {
		wg.Go(func() {
			p := f.principal("alice")

			cfg, err := f.s.Config(coretest.Ctx(p), p)
			if err != nil {
				t.Error(err)

				return
			}

			keys[i] = keyOf(t, cfg)
		})
	}

	// A caller that gives up does not fail the others.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	p := f.principal("alice")

	_, err := f.s.Config(ctx, p)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled caller: %v", err)
	}

	close(f.sts.block)
	wg.Wait()

	if f.sts.calls() != 1 {
		t.Errorf("%d exchanges for %d concurrent callers", f.sts.calls(), callers)
	}

	for _, k := range keys {
		if k != "ASIA1" {
			t.Errorf("key %q", k)
		}
	}
}

func TestCacheBound(t *testing.T) {
	t.Parallel()

	f := newFixture(t, "", WithMaxEntries(3))

	for _, owner := range []string{"a", "b", "c", "d", "e"} {
		p := f.principal(owner)

		_, err := f.s.Config(coretest.Ctx(p), p)
		if err != nil {
			t.Fatal(err)
		}

		f.advance(time.Second)
	}

	if n := f.s.cache.size(); n != 3 {
		t.Errorf("%d entries, want 3", n)
	}

	// The oldest was evicted, the newest kept.
	before := f.sts.calls()
	p := f.principal("e")
	_, _ = f.s.Config(coretest.Ctx(p), p)

	if f.sts.calls() != before {
		t.Error("the newest entry was evicted")
	}

	p = f.principal("a")
	_, _ = f.s.Config(coretest.Ctx(p), p)

	if f.sts.calls() != before+1 {
		t.Error("the oldest entry was kept")
	}
}

func TestNewValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	audit := &coretest.Auditor{}
	ok := config.AWS{Region: "us-west-2", DataPlaneRoleARN: dataRole}

	_, err := New(ctx, &config.Config{AWS: ok}, nil, audit, WithSTS(&fakeSTS{}))
	if err == nil {
		t.Error("web_identity without a relay")
	}

	_, err = New(ctx, &config.Config{AWS: config.AWS{Region: "us-west-2"}}, &fakeTokens{}, audit, WithSTS(&fakeSTS{}))
	if err == nil {
		t.Error("no data plane role")
	}

	_, err = New(ctx, &config.Config{AWS: ok}, &fakeTokens{}, nil)
	if err == nil {
		t.Error("no auditor")
	}

	bad := ok
	bad.CredentialMode = "pod"

	_, err = New(ctx, &config.Config{AWS: bad}, &fakeTokens{}, audit)
	if err == nil {
		t.Error("unknown mode")
	}
}
