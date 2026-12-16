package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// maxAWSTagValue is the longest value of an AWS session tag.
const maxAWSTagValue = 256

// claims is the verified payload of a token. Numbers are json.Number.
type claims map[string]any

// lookup resolves a claim path. A top-level claim with the literal name wins,
// dots included; otherwise the path walks nested objects.
func (c claims) lookup(path string) (any, bool) {
	v, ok := c[path]
	if ok {
		return v, true
	}

	if !strings.Contains(path, ".") {
		return nil, false
	}

	var cur any = map[string]any(c)

	for part := range strings.SplitSeq(path, ".") {
		obj, isObj := cur.(map[string]any)
		if !isObj {
			return nil, false
		}

		cur, ok = obj[part]
		if !ok {
			return nil, false
		}
	}

	return cur, true
}

// text returns the claim at path when it is a non-empty string. Error
// messages name the claim path and never its value.
func (c claims) text(path string) (string, error) {
	v, ok := c.lookup(path)
	if !ok {
		return "", fmt.Errorf("claim %q is missing", path)
	}

	s, ok := v.(string)
	if !ok || s == "" {
		return "", fmt.Errorf("claim %q is not a non-empty string", path)
	}

	return s, nil
}

// nonEmpty reports whether a present claim value carries something.
func nonEmpty(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

// rule is the structural test shared by the access-token rule and the
// principal kind rules.
type rule struct {
	required []string
	absent   []string
	equals   map[string]string
	// strict makes required mean "a non-empty string", which is what an
	// identity value must be. Otherwise it means "present and not empty".
	strict bool
}

// check returns nil when c satisfies the rule, or which part it fails.
//
// absent is literal: a claim that is present with a null value is present.
// Both directions fail closed.
func (r rule) check(c claims) error {
	for _, path := range r.required {
		v, ok := c.lookup(path)
		if !ok || !nonEmpty(v) {
			return fmt.Errorf("claim %q is required", path)
		}

		if _, isString := v.(string); r.strict && !isString {
			return fmt.Errorf("claim %q is not a string", path)
		}
	}

	for _, path := range r.absent {
		if _, ok := c.lookup(path); ok {
			return fmt.Errorf("claim %q must be absent", path)
		}
	}

	for path, want := range r.equals {
		v, _ := c.lookup(path)
		if s, ok := v.(string); !ok || s != want {
			return fmt.Errorf("claim %q does not have the required value", path)
		}
	}

	return nil
}

// kindOrder fixes the order kinds are tried in. The outcome does not depend
// on it: a token must match exactly one.
var kindOrder = []struct {
	name string
	kind core.Kind
}{
	{config.KindUser, core.KindUser},
	{config.KindDelegated, core.KindDelegated},
	{config.KindWorkload, core.KindWorkload},
}

// classify returns the one principal kind whose rule c satisfies.
func classify(is *config.Issuer, c claims) (core.Kind, error) {
	var matched []core.Kind

	for _, k := range kindOrder {
		kr, ok := is.PrincipalKinds[k.name]
		if !ok {
			continue
		}

		r := rule{required: kr.Required, absent: kr.Absent, equals: kr.Equals, strict: true}
		if r.check(c) == nil {
			matched = append(matched, k.kind)
		}
	}

	switch len(matched) {
	case 1:
		return matched[0], nil
	case 0:
		return "", errors.New("the token matches no principal kind")
	default:
		return "", errors.New("the token matches more than one principal kind")
	}
}

// mapClaims builds the principal of a verified token (§5.4). It fills
// everything except TokenID and ExpiresAt.
func mapClaims(is *config.Issuer, c claims) (*core.Principal, error) {
	partition := make([]string, 0, len(is.Partition))

	for _, path := range is.Partition {
		v, err := c.text(path)
		if err != nil {
			return nil, fmt.Errorf("partition: %w", err)
		}

		partition = append(partition, v)
	}

	if len(partition) == 0 {
		return nil, errors.New("the issuer has no partition mapping")
	}

	kind, err := classify(is, c)
	if err != nil {
		return nil, err
	}

	subjectPath := is.Owner.Subject
	if subjectPath == "" {
		subjectPath = "sub"
	}

	subject, err := c.text(subjectPath)
	if err != nil {
		return nil, fmt.Errorf("subject: %w", err)
	}

	p := &core.Principal{
		IssuerName: is.Name,
		Issuer:     is.Issuer,
		Kind:       kind,
		Partition:  partition,
		Subject:    subject,
	}

	if kind == core.KindDelegated {
		if is.Owner.Actor == "" {
			return nil, errors.New("the issuer has no actor mapping")
		}

		p.Actor, err = c.text(is.Owner.Actor)
		if err != nil {
			return nil, fmt.Errorf("actor: %w", err)
		}
	}

	p.Attributes, err = mapAttributes(is, c)
	if err != nil {
		return nil, err
	}

	p.AWSTags, err = mapAWSTags(is, c)
	if err != nil {
		return nil, err
	}

	p.Scopes, err = scopes(c)
	if err != nil {
		return nil, err
	}

	quota := make([]string, 0, len(is.QuotaKey))

	for _, path := range is.QuotaKey {
		v, textErr := c.text(path)
		if textErr != nil {
			return nil, fmt.Errorf("quota key: %w", textErr)
		}

		quota = append(quota, v)
	}

	p.OwnerKey = OwnerKey(p.Issuer, partition, kind, subject, p.Actor)
	p.QuotaKey = quotaKey(p.Issuer, partition, quota)

	if kind != core.KindWorkload {
		p.UserKey = UserKey(p.Issuer, partition, subject)
	}

	return p, nil
}

// mapAttributes exposes the listed claims to policy. An absent claim (or a
// JSON null, which is how many encoders write an unset optional value) omits
// the tag; a value of another type rejects the token.
func mapAttributes(is *config.Issuer, c claims) (map[string]core.Attr, error) {
	out := make(map[string]core.Attr, len(is.Attributes))

	for tag, a := range is.Attributes {
		v, ok := c.lookup(a.Claim)
		if !ok || v == nil {
			continue
		}

		switch a.Type {
		case "string":
			s, isString := v.(string)
			if !isString {
				return nil, fmt.Errorf("attribute %q: claim %q is not a string", tag, a.Claim)
			}

			out[tag] = core.Attr{String: s}
		case "string_set":
			list, isList := v.([]any)
			if !isList {
				return nil, fmt.Errorf("attribute %q: claim %q is not an array of strings", tag, a.Claim)
			}

			set := make([]string, 0, len(list))

			for _, item := range list {
				s, isString := item.(string)
				if !isString {
					return nil, fmt.Errorf("attribute %q: claim %q is not an array of strings", tag, a.Claim)
				}

				if !slices.Contains(set, s) {
					set = append(set, s)
				}
			}

			out[tag] = core.Attr{Set: set, IsSet: true}
		default:
			return nil, fmt.Errorf("attribute %q: unknown type %q", tag, a.Type)
		}
	}

	return out, nil
}

// mapAWSTags projects the listed scalar claims to AWS session tags. An
// absent or null claim omits the tag; an object, an array or a value longer
// than the session tag limit rejects the token.
func mapAWSTags(is *config.Issuer, c claims) (map[string]string, error) {
	out := make(map[string]string, len(is.AWSTags))

	for tag, path := range is.AWSTags {
		v, ok := c.lookup(path)
		if !ok || v == nil {
			continue
		}

		var s string

		switch x := v.(type) {
		case string:
			s = x
		case json.Number:
			s = x.String()
		case bool:
			s = "false"
			if x {
				s = "true"
			}
		default:
			return nil, fmt.Errorf("aws tag %q: claim %q is not a scalar", tag, path)
		}

		if utf8.RuneCountInString(s) > maxAWSTagValue {
			return nil, fmt.Errorf("aws tag %q: claim %q is longer than %d characters", tag, path, maxAWSTagValue)
		}

		out[tag] = s
	}

	return out, nil
}

// scopes reads the scope claim: a space-separated string (RFC 8693, RFC
// 9068) or an array of strings. An absent claim is no scope at all.
func scopes(c claims) ([]string, error) {
	v, ok := c["scope"]
	if !ok || v == nil {
		return nil, nil
	}

	switch x := v.(type) {
	case string:
		return strings.Fields(x), nil
	case []any:
		out := make([]string, 0, len(x))

		for _, item := range x {
			s, isString := item.(string)
			if !isString || s == "" {
				return nil, errors.New(`claim "scope" is not a list of strings`)
			}

			out = append(out, s)
		}

		return out, nil
	default:
		return nil, errors.New(`claim "scope" is not a string`)
	}
}
