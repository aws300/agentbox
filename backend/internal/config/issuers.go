package config

import (
	"errors"
	"fmt"
)

// Issuer is one trusted authorization server and the use of its claims
// (docs/architecture.zh.md §5.3, §5.4). Claim names appear here and in policy
// files and nowhere else in agentbox.
//
// A claim path is a top-level claim name, or a dotted path into nested
// objects ("act.sub"). A top-level claim whose name contains the dots wins.
type Issuer struct {
	// Name is a short local name used in logs and audit.
	Name string `yaml:"name"`
	// Issuer is the exact iss value.
	Issuer string `yaml:"issuer"`
	// Discovery is the OpenID or OAuth metadata document; its issuer must
	// equal Issuer. JWKS names the key set directly. Exactly one is set. A
	// token header never selects where keys come from.
	Discovery string `yaml:"discovery"`
	JWKS      string `yaml:"jwks"`
	// Audience is what aud must contain. Default: server.public_url.
	Audience string `yaml:"audience"`
	// Algorithms are the accepted asymmetric signature algorithms.
	Algorithms []string `yaml:"algorithms"`
	// MaxTokenTTL bounds exp - iat. Default 1h.
	MaxTokenTTL Duration `yaml:"max_token_ttl"`
	// AccessToken tells an access token from other tokens of the issuer.
	AccessToken TokenRule `yaml:"access_token"`

	// Partition lists the claim paths whose values, with the issuer, are the
	// tenant boundary. Every one is required to be a non-empty string.
	Partition []string `yaml:"partition"`
	// Owner names the subject and actor claim paths.
	Owner Owner `yaml:"owner"`
	// PrincipalKinds are the rules that classify a token as user, delegated
	// or workload. A token must match exactly one.
	PrincipalKinds map[string]KindRule `yaml:"principal_kinds"`
	// Attributes are the claims policy may read, by tag name.
	Attributes map[string]Attribute `yaml:"attributes"`
	// AWSTags maps AWS session tag keys to claim paths of scalar claims.
	AWSTags map[string]string `yaml:"aws_tags"`
	// QuotaKey lists the claim paths usage is metered by, inside the
	// partition. Empty: the partition.
	QuotaKey []string `yaml:"quota_key"`
	// AuditTags names the attributes that may appear in audit records.
	AuditTags []string `yaml:"audit_tags"`
}

// TokenRule is a structural test on the claims of a token.
type TokenRule struct {
	// Typ, when set, lists the accepted values of the JOSE typ header
	// (RFC 9068: "at+jwt").
	Typ []string `yaml:"typ"`
	// Required claim paths must be present and non-empty.
	Required []string `yaml:"required"`
	// Absent claim paths must not be present.
	Absent []string `yaml:"absent"`
	// Equals maps claim paths to the string value they must have.
	Equals map[string]string `yaml:"equals"`
}

// KindRule classifies a principal. Same fields as TokenRule, without Typ.
type KindRule struct {
	Required []string          `yaml:"required"`
	Absent   []string          `yaml:"absent"`
	Equals   map[string]string `yaml:"equals"`
}

// Owner names where the owner of resources is read from.
type Owner struct {
	// Subject is the claim path of the subject. Default "sub".
	Subject string `yaml:"subject"`
	// Actor is the claim path of the acting agent of a delegated token.
	Actor string `yaml:"actor"`
}

// Attribute is a claim exposed to policy.
type Attribute struct {
	Claim string `yaml:"claim"`
	// Type is "string" or "string_set". A present claim of another type
	// rejects the token; an absent one omits the tag.
	Type string `yaml:"type"`
}

// The principal kind names of Issuer.PrincipalKinds.
const (
	KindUser      = "user"
	KindDelegated = "delegated"
	KindWorkload  = "workload"
)

func validateIssuers(issuers []Issuer) error {
	var errs []error

	if len(issuers) == 0 {
		errs = append(errs, errors.New("issuers: at least one issuer is required"))
	}

	names, urls := map[string]bool{}, map[string]bool{}

	for i := range issuers {
		is := &issuers[i]
		at := fmt.Sprintf("issuers[%d]", i)

		if is.Name == "" || names[is.Name] {
			errs = append(errs, fmt.Errorf("%s.name %q must be set and unique", at, is.Name))
		}

		names[is.Name] = true

		if is.Issuer == "" || urls[is.Issuer] {
			errs = append(errs, fmt.Errorf("%s.issuer %q must be set and unique", at, is.Issuer))
		}

		urls[is.Issuer] = true

		if (is.Discovery == "") == (is.JWKS == "") {
			errs = append(errs, fmt.Errorf("%s: exactly one of discovery and jwks is required", at))
		}

		if len(is.Algorithms) == 0 {
			errs = append(errs, fmt.Errorf("%s.algorithms is required", at))
		}

		for _, alg := range is.Algorithms {
			if !asymmetric[alg] {
				errs = append(errs, fmt.Errorf("%s.algorithms: %q is not an asymmetric algorithm", at, alg))
			}
		}

		if len(is.Partition) == 0 {
			errs = append(errs, fmt.Errorf("%s.partition is required: it is the tenant boundary", at))
		}

		if len(is.PrincipalKinds) == 0 {
			errs = append(errs, fmt.Errorf("%s.principal_kinds is required", at))
		}

		for kind := range is.PrincipalKinds {
			if kind != KindUser && kind != KindDelegated && kind != KindWorkload {
				errs = append(errs, fmt.Errorf("%s.principal_kinds: unknown kind %q", at, kind))
			}
		}

		if _, ok := is.PrincipalKinds[KindDelegated]; ok && is.Owner.Actor == "" {
			errs = append(errs, fmt.Errorf("%s.owner.actor is required when delegated principals are accepted", at))
		}

		for tag, a := range is.Attributes {
			if a.Claim == "" || (a.Type != "string" && a.Type != "string_set") {
				errs = append(errs, fmt.Errorf(
					"%s.attributes.%s: claim is required and type is string or string_set", at, tag))
			}
		}

		if len(is.AWSTags) > maxSessionTags {
			errs = append(errs, fmt.Errorf("%s.aws_tags: at most %d session tags", at, maxSessionTags))
		}

		errs = append(errs, is.validateSources(at), is.validateRules(at))
	}

	return errors.Join(errs...)
}

// validateSources checks where keys come from and how long a token may live.
func (is *Issuer) validateSources(at string) error {
	var errs []error

	if is.Discovery != "" {
		_, err := httpsURL(at+".discovery", is.Discovery)
		errs = append(errs, err)
	}

	if is.JWKS != "" {
		_, err := httpsURL(at+".jwks", is.JWKS)
		errs = append(errs, err)
	}

	if is.MaxTokenTTL < 0 {
		errs = append(errs, fmt.Errorf("%s.max_token_ttl must not be negative", at))
	}

	return errors.Join(errs...)
}

// validateRules checks the access-token rule and the claim paths. An empty
// claim path would silently match nothing, and an empty access-token rule
// would accept every token of the issuer, an ID token included.
func (is *Issuer) validateRules(at string) error {
	var errs []error

	rule := is.AccessToken
	if len(rule.Typ) == 0 && len(rule.Required) == 0 && len(rule.Absent) == 0 && len(rule.Equals) == 0 {
		errs = append(errs, fmt.Errorf(
			"%s.access_token is required: it tells an access token from the issuer's other tokens", at))
	}

	paths := map[string][]string{
		"access_token.required": rule.Required,
		"access_token.absent":   rule.Absent,
		"access_token.equals":   mapKeys(rule.Equals),
		"partition":             is.Partition,
		"quota_key":             is.QuotaKey,
	}

	for kind, k := range is.PrincipalKinds {
		if len(k.Required) == 0 && len(k.Absent) == 0 && len(k.Equals) == 0 {
			errs = append(errs, fmt.Errorf("%s.principal_kinds.%s: an empty rule matches every token", at, kind))
		}

		paths["principal_kinds."+kind+".required"] = k.Required
		paths["principal_kinds."+kind+".absent"] = k.Absent
		paths["principal_kinds."+kind+".equals"] = mapKeys(k.Equals)
	}

	for key, list := range paths {
		for _, p := range list {
			if p == "" {
				errs = append(errs, fmt.Errorf("%s.%s: a claim path must not be empty", at, key))
			}
		}
	}

	for tag, p := range is.AWSTags {
		if tag == "" || p == "" {
			errs = append(errs, fmt.Errorf("%s.aws_tags: tag keys and claim paths must not be empty", at))
		}
	}

	return errors.Join(errs...)
}

func mapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	return keys
}

// maxSessionTags is the STS limit on session tags.
const maxSessionTags = 50

var asymmetric = map[string]bool{
	"RS256": true, "RS384": true, "RS512": true,
	"PS256": true, "PS384": true, "PS512": true,
	"ES256": true, "ES384": true, "ES512": true,
	"EdDSA": true,
}
