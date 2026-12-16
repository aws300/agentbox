package search

import (
	"log/slog"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// adminLists are the administrator's domain lists, normalised once.
type adminLists struct {
	include []string
	exclude []string
	rules   []adminRule
}

type adminRule struct {
	tag     string
	value   string
	include []string
	exclude []string
}

func newAdminLists(cfg *config.Search, log *slog.Logger) adminLists {
	norm := func(list []string) []string {
		out := make([]string, 0, len(list))

		for _, raw := range list {
			d, err := config.NormalizeDomain(raw)
			if err != nil {
				log.Warn("web search: ignoring an invalid administrator domain", "error", err.Error())

				continue
			}

			if !slices.Contains(out, d) {
				out = append(out, d)
			}
		}

		return out
	}

	a := adminLists{include: norm(cfg.IncludeDomains), exclude: norm(cfg.ExcludeDomains)}

	for _, r := range cfg.DomainRules {
		a.rules = append(a.rules, adminRule{
			tag: r.Tag, value: r.Value, include: norm(r.IncludeDomains), exclude: norm(r.ExcludeDomains),
		})
	}

	return a
}

// matches reports whether the rule applies to p: its attribute is a string
// equal to the rule's value, or a set containing it.
func (r *adminRule) matches(p *core.Principal) bool {
	attr, ok := p.Attributes[r.tag]
	if !ok {
		return false
	}

	if attr.IsSet {
		return slices.Contains(attr.Set, r.value)
	}

	return attr.String == r.value
}

// forPrincipal returns the include and exclude lists that apply to p.
func (a *adminLists) forPrincipal(p *core.Principal) (include, exclude []string) {
	include = slices.Clone(a.include)
	exclude = slices.Clone(a.exclude)

	for i := range a.rules {
		if a.rules[i].matches(p) {
			include = appendNew(include, a.rules[i].include...)
			exclude = appendNew(exclude, a.rules[i].exclude...)
		}
	}

	return include, exclude
}

// merge combines the administrator's lists for p with the caller's lists
// into the filter that is sent. empty is true when nothing may be returned:
// the caller asked only for domains the administrator does not allow, or
// excluded everything it included. Then no call is made, because an empty
// include list would mean "every domain".
//
// Errors never mention a domain of the administrator's lists.
func (a *adminLists) merge(p *core.Principal, callerInclude, callerExclude []string) (*types.DomainFilter, bool, error) {
	adminInclude, adminExclude := a.forPrincipal(p)

	include := callerInclude
	if len(adminInclude) > 0 {
		if len(callerInclude) == 0 {
			include = adminInclude
		} else {
			include = intersect(adminInclude, callerInclude)
		}
	}

	// Exclusions: the administrator's first, so that when the combined list
	// is too long the error is about the caller's part only.
	exclude := appendNew(slices.Clone(adminExclude), callerExclude...)

	restricted := len(callerInclude) > 0 || len(adminInclude) > 0

	// Drop included domains that an exclusion covers anyway. Web Search may
	// or may not accept a domain in both lists; leaving it out is the same
	// answer without the question.
	include = slices.DeleteFunc(include, func(d string) bool {
		return slices.ContainsFunc(exclude, func(x string) bool { return covers(x, d) })
	})

	if restricted && len(include) == 0 {
		return nil, true, nil
	}

	if len(include) > maxSentDomains {
		return nil, false, core.Invalid("include_domains: too many domains; send fewer")
	}

	if len(exclude) > maxSentDomains {
		return nil, false, core.Invalid("exclude_domains: too many domains; send fewer")
	}

	if len(include) == 0 && len(exclude) == 0 {
		return nil, false, nil
	}

	f := &types.DomainFilter{}
	if len(include) > 0 {
		f.Include = include
	}

	if len(exclude) > 0 {
		f.Exclude = exclude
	}

	return f, false, nil
}

// covers reports whether a filter entry for root also matches d: Web Search
// treats a root domain as matching its subdomains.
func covers(root, d string) bool {
	return d == root || strings.HasSuffix(d, "."+root)
}

// intersect returns the domains both lists allow, the more specific of each
// overlapping pair. For admin [example.net] and caller [docs.example.net,
// other.org] it is [docs.example.net]; for admin [docs.example.net] and
// caller [example.net] it is [docs.example.net].
func intersect(admin, caller []string) []string {
	var out []string

	for _, c := range caller {
		for _, a := range admin {
			switch {
			case covers(a, c):
				out = appendNew(out, c)
			case covers(c, a):
				out = appendNew(out, a)
			}
		}
	}

	// A domain already covered by a broader one in the result adds nothing.
	return slices.DeleteFunc(slices.Clone(out), func(d string) bool {
		return slices.ContainsFunc(out, func(o string) bool { return o != d && covers(o, d) })
	})
}

func appendNew(list []string, items ...string) []string {
	for _, it := range items {
		if !slices.Contains(list, it) {
			list = append(list, it)
		}
	}

	return list
}
