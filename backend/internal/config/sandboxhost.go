package config

import (
	"regexp"
	"strconv"
	"strings"
)

// HostPattern is the form of the host names that serve ports inside boxes.
// It is the one place that builds and parses them: the ports proxy, the
// ticket issuer and the router all use it.
//
// A host is <port>-<box id><tail>, where tail is "." and the sandbox domain
// (server.sandbox_domain) or the sandbox suffix (server.sandbox_suffix,
// which begins with "-"). The zero value matches nothing.
type HostPattern struct {
	tail string // ".sandbox.example.net" or "-abx.example.com", lower case
}

// SandboxHosts returns the host pattern the server is configured with.
func (s *Server) SandboxHosts() HostPattern {
	if s.SandboxSuffix != "" {
		return HostPattern{tail: strings.ToLower(s.SandboxSuffix)}
	}

	return DomainHosts(s.SandboxDomain)
}

// DomainHosts returns the pattern <port>-<box id>.<domain>. An empty domain
// gives the zero pattern.
func DomainHosts(domain string) HostPattern {
	domain = strings.ToLower(strings.Trim(domain, "."))
	if domain == "" {
		return HostPattern{}
	}

	return HostPattern{tail: "." + domain}
}

// Enabled reports whether port addresses exist at all.
func (p HostPattern) Enabled() bool { return p.tail != "" }

// hostLabel is <port>-<box id>: a port of one to five digits without a
// leading zero, and the 32 lower case hexadecimal digits of a box id.
var hostLabel = regexp.MustCompile(`^([1-9][0-9]{0,4})-([0-9a-f]{32})$`)

// hostOnly lowers a Host header value and removes an optional ":port".
func hostOnly(host string) string {
	host = strings.ToLower(host)

	if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.Contains(host[i:], "]") {
		if _, err := strconv.ParseUint(host[i+1:], 10, 16); err != nil {
			return "" // not a port: not a host name agentbox serves
		}

		host = host[:i]
	}

	return host
}

// Covers reports whether host lies in the name space of the pattern, whether
// or not it names a port: such a request never belongs to the main domain.
func (p HostPattern) Covers(host string) bool {
	return p.tail != "" && strings.HasSuffix(hostOnly(host), p.tail)
}

// Parse returns the port and the box id a Host header value names. Host
// names are case insensitive and an optional ":port" is ignored; nothing
// else is: no trailing dot, no further label, no other form of the port or
// the box id.
func (p HostPattern) Parse(host string) (port int, boxID string, ok bool) {
	if p.tail == "" {
		return 0, "", false
	}

	label, found := strings.CutSuffix(hostOnly(host), p.tail)
	if !found {
		return 0, "", false
	}

	m := hostLabel.FindStringSubmatch(label)
	if m == nil {
		return 0, "", false
	}

	port, err := strconv.Atoi(m[1])
	if err != nil || port > 65535 {
		return 0, "", false
	}

	return port, m[2], true
}

// Format returns the host name of a port of a box, or "" when port
// addresses are off.
func (p HostPattern) Format(port int, boxID string) string {
	if p.tail == "" {
		return ""
	}

	return strconv.Itoa(port) + "-" + boxID + p.tail
}

// Regexp returns the regular expression of the host names the pattern
// accepts, lower case and without a port, for a gateway route that matches
// on the Host header.
func (p HostPattern) Regexp() string {
	if p.tail == "" {
		return ""
	}

	return `^[1-9][0-9]{0,4}-[0-9a-f]{32}` + regexp.QuoteMeta(p.tail) + `$`
}
