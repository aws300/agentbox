// Package audit writes the audit log (docs/architecture.zh.md §8.3). It
// implements core.Auditor.
//
// One event is one JSON object on one line. Every line carries "log":"audit",
// so a log pipeline can route the audit stream apart from the application log
// even when both go to standard output; WithWriter sends it somewhere else
// altogether. The line has the shape of the application log (time, level,
// msg) followed by the audit fields:
//
//	log             "audit"
//	request_id      the id of the request, as returned to the caller
//	issuer          the registered name of the token's issuer
//	kind            "user", "delegated" or "workload"
//	owner           the opaque owner key of the principal or of the resource
//	tags            the mapped attributes listed in the issuer's audit_tags
//	token_id        a digest identifying the access token
//	background      true for a step started by agentbox, not by a request
//	action          the Cedar action, e.g. "box:create"
//	resource_type   "Environment", "Toolset", "Agent" or "Search"
//	resource_id     the name of the environment, toolset or agent
//	resource_ref    the id of the concrete box or browser, when there is one
//	outcome         "allow", "deny", "ok" or "error"
//	policy          the policy ids that decided, or "scope" / "default-deny"
//	reason          a short machine-readable cause of a deny or an error
//	aws_target      the role or audience of a downstream call
//	source_identity the source identity of the AWS session
//	aws_request_id  the AWS request id; absent when the call was denied locally
//
// Fields with no value are left out, except the ones every event has.
//
// # What can never be written
//
// A raw subject, a token, a ticket and a presigned address must not reach the
// audit log. Three things enforce it:
//
//   - core.AuditEvent has no field for any of them, and of the principal only
//     the issuer name, the kind, the owner key, the token id digest and the
//     tags named in audit_tags are read.
//   - Every string value is checked before it is written. A value that looks
//     like a JWT, a presigned AWS address, a ticket or a bearer credential,
//     or that contains the principal's raw subject or actor, is replaced by
//     "[redacted]".
//   - Values are cut to a bounded length.
package audit

import (
	"context"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// Redacted replaces a value that must not be written.
const Redacted = "[redacted]"

const (
	// maxValue bounds one string value, in bytes. The longest legitimate
	// value is a role ARN.
	maxValue = 512
	// minSubject is the shortest subject searched for inside other values. A
	// shorter one is only redacted where it is the whole value, or it would
	// blank unrelated fields.
	minSubject = 8
	// maxSetValues bounds the members of a set-valued tag in one record.
	maxSetValues = 64
)

// jwt matches the start of a compact JWS or JWE: a base64url JSON header and
// two more dots.
var jwt = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]*\.`)

// markers are substrings, compared in lower case, of things that carry a
// credential: a presigned AWS address, a ticket or token in a query string,
// an Authorization header value.
var markers = []string{
	"x-amz-signature",
	"x-amz-security-token",
	"x-amz-credential",
	"ticket=",
	"token=",
	"bearer ",
}

// Logger writes audit events. It is safe for concurrent use.
type Logger struct {
	handler slog.Handler
	// tags is, per issuer name, the attribute names that may be written.
	tags map[string][]string
	now  func() time.Time
}

var _ core.Auditor = (*Logger)(nil)

// Option configures a Logger.
type Option func(*options)

type options struct {
	w io.Writer
}

// WithWriter sends the audit stream to w instead of standard output. Each
// event is one Write of one line; writes are serialized.
func WithWriter(w io.Writer) Option {
	return func(o *options) { o.w = w }
}

// New returns the audit logger. cfg supplies, per issuer, the names of the
// mapped attributes that may appear in a record (issuers[].audit_tags); an
// attribute that is not listed there is never written. cfg may be nil, in
// which case no tag is written.
func New(cfg *config.Config, opts ...Option) *Logger {
	o := options{w: os.Stdout}
	for _, opt := range opts {
		opt(&o)
	}

	l := &Logger{
		handler: slog.NewJSONHandler(o.w, nil).WithAttrs([]slog.Attr{slog.String("log", "audit")}),
		tags:    map[string][]string{},
		now:     time.Now,
	}

	if cfg != nil {
		for i := range cfg.Issuers {
			names := slices.Clone(cfg.Issuers[i].AuditTags)
			slices.Sort(names)
			l.tags[cfg.Issuers[i].Name] = slices.Compact(names)
		}
	}

	return l
}

// Record implements core.Auditor. It writes the event synchronously, as one
// line, so that a decision is on record before the call it allowed proceeds.
// It does no network or disk I/O of its own beyond that single write, and it
// never returns an error or panics: a failed write is dropped, because an
// audit sink that is down must not take requests down with it.
func (l *Logger) Record(ctx context.Context, ev core.AuditEvent) {
	defer func() { _ = recover() }()

	at := ev.Time
	if at.IsZero() {
		at = l.now()
	}

	requestID := ev.RequestID
	if requestID == "" {
		requestID = core.RequestID(ctx)
	}

	// The raw subject and actor are read only to keep them out of the record.
	var secrets []string

	p := ev.Principal
	if p != nil {
		secrets = []string{p.Subject, p.Actor}
	}

	c := cleaner{secrets: secrets}
	rec := slog.NewRecord(at.UTC(), slog.LevelInfo, "audit", 0)

	rec.AddAttrs(slog.String("request_id", c.clean(requestID)))

	owner := ev.OwnerKey

	if p != nil {
		owner = p.OwnerKey

		rec.AddAttrs(
			slog.String("issuer", c.clean(p.IssuerName)),
			slog.String("kind", c.clean(string(p.Kind))),
		)
	}

	rec.AddAttrs(slog.String("owner", c.clean(owner)))

	if p != nil {
		if tags := l.auditTags(p, c); len(tags) > 0 {
			rec.AddAttrs(slog.Attr{Key: "tags", Value: slog.GroupValue(tags...)})
		}

		rec.AddAttrs(slog.String("token_id", c.clean(p.TokenID)))
	}

	rec.AddAttrs(
		slog.Bool("background", ev.Background),
		slog.String("action", c.clean(string(ev.Action))),
		slog.String("resource_type", c.clean(ev.Resource.Type)),
		slog.String("resource_id", c.clean(ev.Resource.ID)),
	)
	addOptional(&rec, "resource_ref", c.clean(ev.Resource.Ref))
	rec.AddAttrs(slog.String("outcome", c.clean(ev.Outcome)))
	addOptional(&rec, "policy", c.clean(ev.Policy))
	addOptional(&rec, "reason", c.clean(ev.Reason))
	addOptional(&rec, "aws_target", c.clean(ev.AWSTarget))
	addOptional(&rec, "source_identity", c.clean(ev.SourceIdentity))
	addOptional(&rec, "aws_request_id", c.clean(ev.AWSRequestID))

	// The context is not passed on: nothing in it belongs in the record, and
	// a cancelled request must still be audited.
	_ = l.handler.Handle(context.WithoutCancel(ctx), rec)
}

func addOptional(rec *slog.Record, key, value string) {
	if value != "" {
		rec.AddAttrs(slog.String(key, value))
	}
}

// auditTags returns the principal's attributes that its issuer allows in
// audit, in name order.
func (l *Logger) auditTags(p *core.Principal, c cleaner) []slog.Attr {
	var out []slog.Attr

	for _, name := range l.tags[p.IssuerName] {
		a, ok := p.Attributes[name]
		if !ok {
			continue
		}

		if !a.IsSet {
			out = append(out, slog.String(name, c.clean(a.String)))

			continue
		}

		set := a.Set
		if len(set) > maxSetValues {
			set = set[:maxSetValues]
		}

		vals := make([]string, len(set))
		for i, s := range set {
			vals[i] = c.clean(s)
		}

		out = append(out, slog.Any(name, vals))
	}

	return out
}

// cleaner decides what a string value is written as.
type cleaner struct {
	// secrets are values of this event that must not appear anywhere.
	secrets []string
}

// clean returns s, cut to maxValue, or Redacted when s must not be written.
func (c cleaner) clean(s string) string {
	if s == "" {
		return ""
	}

	if sensitive(s) {
		return Redacted
	}

	for _, secret := range c.secrets {
		if secret == "" {
			continue
		}

		if s == secret || (len(secret) >= minSubject && strings.Contains(s, secret)) {
			return Redacted
		}
	}

	if len(s) > maxValue {
		s = s[:maxValue]
		// Do not leave half a rune at the cut.
		for s != "" {
			r, size := utf8.DecodeLastRuneInString(s)
			if r != utf8.RuneError || size != 1 {
				break
			}

			s = s[:len(s)-1]
		}

		s += "..."
	}

	return s
}

// sensitive reports whether s looks like it carries a credential.
func sensitive(s string) bool {
	if jwt.MatchString(s) {
		return true
	}

	lower := strings.ToLower(s)
	for _, m := range markers {
		if strings.Contains(lower, m) {
			return true
		}
	}

	return false
}
