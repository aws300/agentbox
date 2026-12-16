package audit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/audit"
	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

// A syntactically valid JWT made of fake material.
const fakeJWT = "eyJhbGciOiJSUzI1NiIsInR5cCI6ImF0K2p3dCJ9.eyJzdWIiOiJhbGljZSIsImlzcyI6Imh0dHBzOi8vaXNzdWVyLnRlc3QifQ.c2lnbmF0dXJl"

const presigned = "wss://example.test/browser-streams/aws.browser.v1/sessions/01ABC/live-view" +
	"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=0123456789abcdef"

// buffer is a writer safe for concurrent use that counts its writes.
type buffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	writes int
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.writes++

	return b.buf.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func cfg(auditTags ...string) *config.Config {
	return &config.Config{Issuers: []config.Issuer{
		{Name: "test", AuditTags: auditTags},
		{Name: "other", AuditTags: []string{"secret"}},
	}}
}

// one records ev and returns the line and its decoded fields.
func one(ctx context.Context, t *testing.T, c *config.Config, ev core.AuditEvent) (string, map[string]any) {
	t.Helper()

	var out buffer

	audit.New(c, audit.WithWriter(&out)).Record(ctx, ev)

	line := out.String()
	if strings.Count(line, "\n") != 1 || !strings.HasSuffix(line, "\n") || out.writes != 1 {
		t.Fatalf("an event must be one line in one write, got %d writes: %q", out.writes, line)
	}

	var fields map[string]any

	err := json.Unmarshal([]byte(line), &fields)
	if err != nil {
		t.Fatalf("not JSON: %v: %q", err, line)
	}

	return line, fields
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}

func TestFieldSet(t *testing.T) {
	t.Parallel()

	p := coretest.Principal("a")
	p.Attributes["dept"] = core.Attr{Set: []string{"d_3", "d_17"}, IsSet: true}
	p.Attributes["tier"] = core.Attr{String: "pro"}

	at := time.Date(2026, 12, 16, 8, 30, 0, 123, time.FixedZone("x", 3600))

	line, got := one(coretest.Ctx(p), t, cfg("dept", "tier"), core.AuditEvent{
		Time:           at,
		Principal:      p,
		Action:         core.ActionBoxExec,
		Resource:       core.Environment("code", "box-1"),
		Outcome:        core.OutcomeOK,
		Policy:         "default-box",
		Reason:         "",
		AWSTarget:      "arn:aws:iam::111122223333:role/agentbox-data-plane",
		SourceIdentity: "src-owner-a",
		AWSRequestID:   "aws-req-1",
	})

	want := map[string]any{
		"time":            "2026-12-16T07:30:00.000000123Z",
		"level":           "INFO",
		"msg":             "audit",
		"log":             "audit",
		"request_id":      "req-test",
		"issuer":          "test",
		"kind":            "delegated",
		"owner":           "owner-a",
		"tags":            map[string]any{"dept": []any{"d_3", "d_17"}, "tier": "pro"},
		"token_id":        "tok-a",
		"background":      false,
		"action":          "box:exec",
		"resource_type":   "Environment",
		"resource_id":     "code",
		"resource_ref":    "box-1",
		"outcome":         "ok",
		"policy":          "default-box",
		"aws_target":      "arn:aws:iam::111122223333:role/agentbox-data-plane",
		"source_identity": "src-owner-a",
		"aws_request_id":  "aws-req-1",
	}

	if fmt.Sprint(keys(got)) != fmt.Sprint(keys(want)) {
		t.Fatalf("fields = %v\nwant     %v", keys(got), keys(want))
	}

	for k, v := range want {
		if fmt.Sprint(got[k]) != fmt.Sprint(v) {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}

	// Nothing of the principal but what is listed above.
	for _, raw := range []string{p.Subject, p.Actor, p.Issuer, p.UserKey, p.QuotaKey, "p1", "Project"} {
		if strings.Contains(line, raw) {
			t.Errorf("the record contains %q: %s", raw, line)
		}
	}
}

func TestLocalDenyHasNoAWSFields(t *testing.T) {
	t.Parallel()

	p := coretest.Principal("a")

	_, got := one(coretest.Ctx(p), t, cfg(), core.AuditEvent{
		Principal: p,
		Action:    core.ActionBrowserDirect,
		Resource:  core.Environment("browser", ""),
		Outcome:   core.OutcomeDeny,
		Policy:    "no-direct-cdp",
		Reason:    "forbid",
	})

	for _, k := range []string{"aws_target", "source_identity", "aws_request_id", "resource_ref", "tags"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s is present on a local deny", k)
		}
	}

	if got["outcome"] != "deny" || got["policy"] != "no-direct-cdp" || got["reason"] != "forbid" {
		t.Errorf("decision fields = %v", got)
	}

	// With no time on the event, the record is stamped now.
	at, err := time.Parse(time.RFC3339Nano, got["time"].(string))
	if err != nil || time.Since(at) > time.Minute {
		t.Errorf("time = %v (%v)", got["time"], err)
	}
}

func TestBackgroundEvent(t *testing.T) {
	t.Parallel()

	_, got := one(context.Background(), t, cfg(), core.AuditEvent{
		OwnerKey:   "owner-b",
		Background: true,
		Action:     core.ActionBoxStop,
		Resource:   core.Environment("code", "box-9"),
		Outcome:    core.OutcomeOK,
		Reason:     "idle_timeout",
	})

	if got["owner"] != "owner-b" || got["background"] != true || got["reason"] != "idle_timeout" {
		t.Errorf("fields = %v", got)
	}

	for _, k := range []string{"issuer", "kind", "token_id", "tags"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s is present without a principal", k)
		}
	}
}

func TestTagFiltering(t *testing.T) {
	t.Parallel()

	p := coretest.Principal("a")
	p.Attributes["dept"] = core.Attr{Set: []string{"d_17"}, IsSet: true}
	p.Attributes["email"] = core.Attr{String: "person@example.test"}
	p.Attributes["secret"] = core.Attr{String: "only-for-the-other-issuer"}

	ev := core.AuditEvent{Principal: p, Action: core.ActionBoxExec, Resource: core.Environment("code", "")}

	// Only the names in this issuer's audit_tags; a listed name the token
	// does not have is left out.
	line, got := one(coretest.Ctx(p), t, cfg("dept", "cost_center"), ev)

	tags, _ := got["tags"].(map[string]any)
	if len(tags) != 1 || fmt.Sprint(tags["dept"]) != "[d_17]" {
		t.Errorf("tags = %v", got["tags"])
	}

	if strings.Contains(line, "person@example.test") || strings.Contains(line, "only-for-the-other-issuer") {
		t.Errorf("an unlisted attribute was written: %s", line)
	}

	// No audit_tags, an unknown issuer, or no configuration: no tags at all.
	unknown := coretest.Principal("a")
	unknown.IssuerName = "unregistered"
	unknown.Attributes["dept"] = core.Attr{String: "d_17"}

	for name, c := range map[string]struct {
		cfg *config.Config
		p   *core.Principal
	}{
		"no audit_tags":  {cfg(), p},
		"unknown issuer": {cfg("dept"), unknown},
		"nil config":     {nil, p},
	} {
		ev.Principal = c.p

		line, got := one(coretest.Ctx(c.p), t, c.cfg, ev)
		if _, ok := got["tags"]; ok || strings.Contains(line, "d_17") {
			t.Errorf("%s: tags were written: %s", name, line)
		}
	}
}

func TestRedaction(t *testing.T) {
	t.Parallel()

	p := coretest.Principal("a")
	p.Subject = "auth0|6f1c2d3e4b5a"
	p.Actor = "agent-7f3a9c21"
	p.Attributes["dept"] = core.Attr{Set: []string{"d_17", fakeJWT}, IsSet: true}
	p.Attributes["note"] = core.Attr{String: "user " + p.Subject}

	line, got := one(core.WithRequestID(context.Background(), fakeJWT), t, cfg("dept", "note"), core.AuditEvent{
		Principal:      p,
		Action:         core.Action("Bearer " + fakeJWT),
		Resource:       core.Resource{Type: core.ResourceEnvironment, ID: presigned, Ref: "wss://h.test/cdp?ticket=abc123"},
		Outcome:        core.OutcomeError,
		Policy:         "see https://h.test/x?access_token=abc",
		Reason:         "upstream said: " + fakeJWT,
		AWSTarget:      "https://h.test/?X-Amz-Security-Token=FQoGZXIvYXdzEJr",
		SourceIdentity: p.Subject,
		AWSRequestID:   "for " + p.Actor,
	})

	for _, k := range []string{
		"request_id", "action", "resource_id", "resource_ref", "policy", "reason", "aws_target",
		"source_identity", "aws_request_id",
	} {
		if got[k] != audit.Redacted {
			t.Errorf("%s = %v, want it redacted", k, got[k])
		}
	}

	tags, _ := got["tags"].(map[string]any)
	if fmt.Sprint(tags["dept"]) != "[d_17 "+audit.Redacted+"]" || tags["note"] != audit.Redacted {
		t.Errorf("tags = %v", tags)
	}

	for _, secret := range []string{
		fakeJWT, "eyJ", "X-Amz-Signature", "0123456789abcdef", "ticket=", "abc123", "access_token",
		"FQoGZXIvYXdzEJr", p.Subject, p.Actor,
	} {
		if strings.Contains(line, secret) {
			t.Errorf("the record contains %q: %s", secret, line)
		}
	}

	// What is not sensitive is untouched.
	if got["owner"] != "owner-a" || got["outcome"] != "error" || got["token_id"] != "tok-a" {
		t.Errorf("ordinary fields were changed: %v", got)
	}
}

func TestShortSubjectIsRedactedOnlyAsAWholeValue(t *testing.T) {
	t.Parallel()

	p := coretest.Principal("a")
	p.Subject, p.Actor = "42", ""

	_, got := one(coretest.Ctx(p), t, cfg(), core.AuditEvent{
		Principal:      p,
		Action:         core.ActionBoxExec,
		Resource:       core.Environment("code", "box-42"),
		SourceIdentity: "42",
	})

	if got["source_identity"] != audit.Redacted {
		t.Errorf("source_identity = %v", got["source_identity"])
	}

	if got["resource_ref"] != "box-42" {
		t.Errorf("resource_ref = %v: a short subject blanked an unrelated value", got["resource_ref"])
	}
}

func TestLongValueIsCut(t *testing.T) {
	t.Parallel()

	p := coretest.Principal("a")

	_, got := one(coretest.Ctx(p), t, cfg(), core.AuditEvent{
		Principal: p,
		Action:    core.ActionBoxExec,
		Resource:  core.Environment("code", ""),
		Reason:    strings.Repeat("é", 4000),
	})

	reason, _ := got["reason"].(string)
	if len(reason) > 600 || !strings.HasSuffix(reason, "...") || strings.ContainsRune(reason, '�') {
		t.Errorf("reason has %d bytes: %q", len(reason), reason[len(reason)-8:])
	}
}

type failing struct{}

func (failing) Write([]byte) (int, error) { return 0, errors.New("sink is down") }

type panicking struct{}

func (panicking) Write([]byte) (int, error) { panic("sink exploded") }

func TestRecordNeverFails(t *testing.T) {
	t.Parallel()

	p := coretest.Principal("a")
	ev := core.AuditEvent{Principal: p, Action: core.ActionBoxExec, Resource: core.Environment("code", "")}

	audit.New(cfg(), audit.WithWriter(failing{})).Record(coretest.Ctx(p), ev)
	audit.New(cfg(), audit.WithWriter(panicking{})).Record(coretest.Ctx(p), ev)

	// A cancelled request is still audited.
	ctx, cancel := context.WithCancel(coretest.Ctx(p))
	cancel()

	_, got := one(ctx, t, cfg(), ev)
	if got["action"] != "box:exec" {
		t.Errorf("fields = %v", got)
	}

	// The zero event does not panic either.
	one(context.Background(), t, nil, core.AuditEvent{})
}

func TestConcurrentUse(t *testing.T) {
	t.Parallel()

	var out buffer

	l := audit.New(cfg("dept"), audit.WithWriter(&out))

	const workers, rounds = 16, 100

	var wg sync.WaitGroup

	for w := range workers {
		wg.Add(1)

		go func() {
			defer wg.Done()

			p := coretest.Principal(fmt.Sprintf("w%d", w))
			p.Attributes["dept"] = core.Attr{Set: []string{"d_1", "d_2"}, IsSet: true}

			for i := range rounds {
				l.Record(coretest.Ctx(p), core.AuditEvent{
					Principal: p,
					Action:    core.ActionBoxExec,
					Resource:  core.Environment("code", fmt.Sprintf("box-%d", i)),
					Outcome:   core.OutcomeAllow,
				})
			}
		}()
	}

	wg.Wait()

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != workers*rounds {
		t.Fatalf("%d lines, want %d", len(lines), workers*rounds)
	}

	perOwner := map[string]int{}

	for _, line := range lines {
		var fields map[string]any

		err := json.Unmarshal([]byte(line), &fields)
		if err != nil {
			t.Fatalf("interleaved or broken line: %q", line)
		}

		perOwner[fields["owner"].(string)]++
	}

	for owner, n := range perOwner {
		if n != rounds {
			t.Errorf("%s has %d events, want %d", owner, n, rounds)
		}
	}
}
