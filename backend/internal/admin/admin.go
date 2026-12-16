// Package admin implements the administration subcommands of the server
// binary. They are run by an operator next to a running server, with the same
// two configuration files, and write directly to the shared state store;
// there is no network API for them.
//
//	server revoke-token   --issuer NAME --jti ID [--ttl 1h5m]
//	server revoke-token   --token-id DIGEST [--ttl 24h]
//	server revoke-subject --issuer NAME --partition VALUE... --subject SUB --ttl 720h
//
// revoke-token puts one access token on the revocation list. The token is
// named by its issuer and its jti claim, or by the token_id of an audit
// record (a digest of the two, which is all agentbox logs of a token). A
// token of an issuer that omits jti has no jti to name; use its token_id.
//
// revoke-subject puts a subject on the list: while it is there, every token
// of that issuer with those partition values and that subject is refused,
// including tokens issued later and tokens of agents acting for the subject.
//
// Both write exactly the keys token verification reads on every request
// (identity.TokenRevocationKey, identity.SubjectRevocationKey), so a
// revocation takes effect on every replica at once. It ends by itself after
// the ttl and cannot be withdrawn before that: the store never shortens a
// revocation. Revoke a token for at least its remaining lifetime, and a
// subject for as long as the issuer may still hold valid tokens for it.
//
// The commands refuse to run when the state store is process memory: the
// revocation would exist only in the command's own process.
package admin

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/identity"
)

// The subcommands.
const (
	RevokeToken   = "revoke-token"
	RevokeSubject = "revoke-subject"
)

const (
	// defaultTokenTTL is how long a token named by token id stays revoked
	// when --ttl is not given: its issuer, and so its longest lifetime, is
	// not known.
	defaultTokenTTL = 24 * time.Hour
	// defaultIssuerTokenTTL is the issuer's max_token_ttl when unset, as in
	// internal/identity.
	defaultIssuerTokenTTL = time.Hour
	// expiryMargin covers the clock skew token verification tolerates.
	expiryMargin = 5 * time.Minute
)

// ErrMemoryStore is returned when the state store is process memory.
var ErrMemoryStore = errors.New(
	"the state store is process memory (dependencies.redis is not set): a revocation written by this command " +
		"would exist only in this process and no server would see it; run it with the configuration of a " +
		"deployment that uses Redis")

// Usage is the help text of the subcommands.
const Usage = `Administration subcommands (they need the same configuration as the server):

  server revoke-token   --issuer NAME --jti ID [--ttl DURATION]
  server revoke-token   --token-id DIGEST [--ttl DURATION]
      Refuse one access token. --ttl defaults to the issuer's max_token_ttl
      plus a margin, or to 24h with --token-id (the token_id of an audit record).

  server revoke-subject --issuer NAME --partition VALUE [--partition VALUE...] --subject SUB --ttl DURATION
      Refuse every token of a subject. --partition gives the values of the
      issuer's partition claims, in the order they are configured.

--issuer is the name or the issuer URL of an issuer in agentbox.yaml. A
revocation ends after its ttl and cannot be withdrawn earlier.
`

// Is reports whether name is an administration subcommand.
func Is(name string) bool {
	return name == RevokeToken || name == RevokeSubject
}

// Command is a parsed subcommand.
type Command struct {
	name      string
	issuer    string
	jti       string
	tokenID   string
	subject   string
	partition []string
	ttl       time.Duration
}

// Parse reads the arguments of the subcommand name. Mistakes in the usage are
// reported here, before any configuration is loaded or store opened; flag
// errors and -h are also written to errOut.
func Parse(name string, args []string, errOut io.Writer) (*Command, error) {
	if !Is(name) {
		return nil, fmt.Errorf("unknown subcommand %q", name)
	}

	c := &Command{name: name}

	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() { _, _ = io.WriteString(errOut, Usage) }
	fs.StringVar(&c.issuer, "issuer", "", "name or issuer URL of a configured issuer")
	fs.DurationVar(&c.ttl, "ttl", 0, "how long the revocation lasts, e.g. 90m or 720h")

	if name == RevokeToken {
		fs.StringVar(&c.jti, "jti", "", "the jti claim of the token")
		fs.StringVar(&c.tokenID, "token-id", "", "the token_id of an audit record, instead of --issuer and --jti")
	} else {
		fs.StringVar(&c.subject, "subject", "", "the subject, as in the issuer's subject claim")
		fs.Func("partition", "a value of the issuer's partition claims, in configured order (repeat)",
			func(v string) error {
				c.partition = append(c.partition, v)

				return nil
			})
	}

	err := fs.Parse(args)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	if fs.NArg() > 0 {
		return nil, fmt.Errorf("%s: unexpected argument %q", name, fs.Arg(0))
	}

	err = c.check()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	return c, nil
}

// check validates what does not need the configuration.
func (c *Command) check() error {
	if c.ttl < 0 {
		return errors.New("--ttl must be positive")
	}

	if c.name == RevokeSubject {
		switch {
		case c.issuer == "" || c.subject == "" || len(c.partition) == 0:
			return errors.New("--issuer, --partition and --subject are required")
		case slices.Contains(c.partition, ""):
			return errors.New("--partition must not be empty")
		case c.ttl == 0:
			return errors.New("--ttl is required: a subject stays revoked for exactly that long")
		}

		return nil
	}

	switch {
	case c.tokenID != "" && (c.jti != "" || c.issuer != ""):
		return errors.New("--token-id replaces --issuer and --jti; give one or the other")
	case c.tokenID != "" && !isDigest(c.tokenID):
		return errors.New("--token-id is not a token_id of an audit record")
	case c.tokenID == "" && (c.issuer == "" || c.jti == ""):
		return errors.New("--issuer and --jti are required (or --token-id)")
	}

	return nil
}

// isDigest reports whether s has the form of identity.TokenID: lowercase hex.
func isDigest(s string) bool {
	if len(s) < 32 || len(s)%2 != 0 {
		return false
	}

	return strings.Trim(s, "0123456789abcdef") == ""
}

// Run writes the revocation to store and reports it on out. cfg is the
// agentbox configuration the server runs with; shared is whether store is the
// store the servers share (app.OpenStore). Nothing is written when the issuer
// is not a configured one, when the partition does not fit the issuer, or
// when the store is not shared.
func (c *Command) Run(ctx context.Context, cfg *config.Config, store core.Store, shared bool, out io.Writer) error {
	key, what, ttl, err := c.resolve(cfg)
	if err != nil {
		return fmt.Errorf("%s: %w", c.name, err)
	}

	if !shared {
		return fmt.Errorf("%s: %w", c.name, ErrMemoryStore)
	}

	err = store.Revoke(ctx, key, ttl)
	if err != nil {
		return fmt.Errorf("%s: write the revocation: %w", c.name, err)
	}

	// Read it back the way token verification will.
	revoked, err := store.Revoked(ctx, key)
	if err != nil {
		return fmt.Errorf("%s: read the revocation back: %w", c.name, err)
	}

	if !revoked {
		return fmt.Errorf("%s: the store accepted the revocation but does not report it", c.name)
	}

	_, _ = fmt.Fprintf(out, "revoked %s for %s (until about %s)\n",
		what, ttl, time.Now().Add(ttl).UTC().Format(time.RFC3339))

	return nil
}

// resolve returns the revocation key, a description for the operator and the
// ttl.
func (c *Command) resolve(cfg *config.Config) (key, what string, ttl time.Duration, err error) {
	if c.tokenID != "" {
		return identity.TokenRevocationKey(c.tokenID), "the token with token_id " + c.tokenID,
			orDefault(c.ttl, defaultTokenTTL), nil
	}

	is, err := issuer(cfg, c.issuer)
	if err != nil {
		return "", "", 0, err
	}

	if c.name == RevokeToken {
		tokenID := identity.TokenID(is.Issuer, c.jti)
		ttl = orDefault(c.ttl, is.MaxTokenTTL.Or(defaultIssuerTokenTTL)+expiryMargin)

		return identity.TokenRevocationKey(tokenID),
			fmt.Sprintf("the token of issuer %q with token_id %s", is.Name, tokenID), ttl, nil
	}

	if len(c.partition) != len(is.Partition) {
		return "", "", 0, fmt.Errorf(
			"issuer %q has %d partition claim(s) (%s); give one --partition value for each, in that order",
			is.Name, len(is.Partition), strings.Join(is.Partition, ", "))
	}

	return identity.SubjectRevocationKey(is.Issuer, c.partition, c.subject),
		fmt.Sprintf("every token of the subject in the given partition of issuer %q", is.Name), c.ttl, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}

	return def
}

// issuer finds a configured issuer by its name or its issuer URL. A
// revocation for an issuer agentbox does not trust could never match a
// token, so an unknown one is an error rather than a silent no-op.
func issuer(cfg *config.Config, ref string) (*config.Issuer, error) {
	names := make([]string, 0, len(cfg.Issuers))

	for i := range cfg.Issuers {
		is := &cfg.Issuers[i]
		if ref == is.Name || ref == is.Issuer {
			return is, nil
		}

		names = append(names, is.Name)
	}

	return nil, fmt.Errorf("--issuer %q is not a configured issuer (configured: %s)", ref, strings.Join(names, ", "))
}
