package config

import (
	"errors"
	"fmt"
	"strings"
)

// MaxAdminDomains bounds each of the administrator's merged domain lists:
// the union of the global list and every rule's list. The caller may send up
// to 50 domains per list too, and Web Search accepts at most 100 per list, so
// a merged list always fits.
const MaxAdminDomains = 50

// maxDomainLen is the longest domain name Web Search accepts.
const maxDomainLen = 253

// Search configures web search (docs/architecture.zh.md §6.3).
//
// The administrator's lists are merged into every query before it is sent,
// and callers never see them:
//
//   - Exclusions are a union: the global list, every matching rule's list and
//     the caller's list.
//   - Inclusions: the administrator's include list for a principal is the
//     global list plus every matching rule's list. When it is not empty, the
//     caller can only narrow it (the query goes to the intersection with the
//     caller's list, or to the administrator's list when the caller sends
//     none); an empty intersection returns no results. When it is empty the
//     caller's list is used as is.
type Search struct {
	// Enabled turns the capability on. Web Search exists in six regions
	// only; see docs.
	Enabled bool `yaml:"enabled"`
	// IncludeDomains and ExcludeDomains are the administrator's lists,
	// merged into every query before it is sent. Callers never see them.
	IncludeDomains []string `yaml:"include_domains"`
	ExcludeDomains []string `yaml:"exclude_domains"`
	// DomainRules add lists for principals that have a policy tag.
	DomainRules []DomainRule `yaml:"domain_rules"`
}

// DomainRule applies domain lists to principals whose attribute Tag has (or,
// for a set, contains) Value.
type DomainRule struct {
	Tag            string   `yaml:"tag"`
	Value          string   `yaml:"value"`
	IncludeDomains []string `yaml:"include_domains"`
	ExcludeDomains []string `yaml:"exclude_domains"`
}

func (s *Search) validate() error {
	var errs []error

	include := map[string]bool{}
	exclude := map[string]bool{}

	collect := func(where string, list []string, into map[string]bool) {
		for _, d := range list {
			n, err := NormalizeDomain(d)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", where, err))

				continue
			}

			into[n] = true
		}
	}

	collect("search.include_domains", s.IncludeDomains, include)
	collect("search.exclude_domains", s.ExcludeDomains, exclude)

	for i := range s.DomainRules {
		r := &s.DomainRules[i]
		where := fmt.Sprintf("search.domain_rules[%d]", i)

		if r.Tag == "" || r.Value == "" {
			errs = append(errs, fmt.Errorf("%s: tag and value are required", where))
		}

		if len(r.IncludeDomains) == 0 && len(r.ExcludeDomains) == 0 {
			errs = append(errs, fmt.Errorf("%s: a rule needs include_domains or exclude_domains", where))
		}

		collect(where+".include_domains", r.IncludeDomains, include)
		collect(where+".exclude_domains", r.ExcludeDomains, exclude)
	}

	if len(include) > MaxAdminDomains {
		errs = append(errs, fmt.Errorf("search: at most %d distinct include domains in total", MaxAdminDomains))
	}

	if len(exclude) > MaxAdminDomains {
		errs = append(errs, fmt.Errorf("search: at most %d distinct exclude domains in total", MaxAdminDomains))
	}

	return errors.Join(errs...)
}

// NormalizeDomain returns a domain filter entry in the form Web Search
// expects: a bare ASCII host name such as "example.net", lower case, without
// a scheme, port, path or trailing dot. A root domain also matches its
// subdomains, so wildcards are neither needed nor accepted. Internationalised
// names must be given in their punycode (xn--) form.
func NormalizeDomain(raw string) (string, error) {
	d := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	if d == "" {
		return "", errors.New("empty domain")
	}

	if len(d) > maxDomainLen {
		return "", fmt.Errorf("domain %q is longer than %d characters", clipDomain(d, 40), maxDomainLen)
	}

	for label := range strings.SplitSeq(d, ".") {
		if !validDomainLabel(label) {
			return "", fmt.Errorf("%q is not a domain name such as example.net "+
				"(no scheme, port, path or wildcard; punycode for non-ASCII names)", clipDomain(raw, 80))
		}
	}

	return d, nil
}

func validDomainLabel(label string) bool {
	if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}

	for i := range len(label) {
		c := label[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}

	return true
}

func clipDomain(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "..."
}
