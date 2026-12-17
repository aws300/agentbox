package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Server is how agentbox is addressed from outside.
type Server struct {
	// PublicURL is the address of agentbox, for example
	// https://agentbox.example.com. It is also the default audience access
	// tokens must carry and the base of the CDP proxy and view page links.
	PublicURL string `yaml:"public_url"`
	// SandboxDomain is the separate domain that serves ports inside boxes,
	// as https://<port>-<box id>.<sandbox domain>. It must not be the domain
	// of PublicURL or a subdomain of it: what a box serves is untrusted web
	// content. Empty turns port addresses off.
	SandboxDomain string `yaml:"sandbox_domain"`
	// SandboxSuffix is the alternative to SandboxDomain for a deployment
	// that has one wildcard certificate: with "-abx.example.com" ports are
	// served as https://<port>-<box id>-abx.example.com, a single label in
	// front of example.com, which *.example.com covers. It begins with "-"
	// and names the parent domain; at most one of SandboxDomain and
	// SandboxSuffix may be set.
	//
	// With a suffix, what a box serves shares its registrable domain with
	// everything else that lives under the parent: browsers treat them as
	// the same site, and a box receives every cookie set with
	// Domain=<parent>. A separate registrable domain (SandboxDomain) remains
	// the recommended form. The E2B compatibility layer needs SandboxDomain:
	// the E2B SDK builds <port>-<id>.<domain> itself.
	SandboxSuffix string `yaml:"sandbox_suffix"`
	// SandboxFrameAncestors lists the origins whose pages may show a port
	// of a box in a frame, for example ["https://console.example.com"]: an
	// application that embeds a box's desktop or preview. Each is an origin
	// and nothing more (https://host[:port]; http only for localhost), with
	// no wildcard. Empty, the default: a port cannot be framed by another
	// origin. Responses of ports then carry "Content-Security-Policy:
	// frame-ancestors" with exactly these origins. The session cookie of a
	// port is SameSite=Lax, so an embedding page must be on the same site
	// as the sandbox hosts for the session to work inside its frame.
	SandboxFrameAncestors []string `yaml:"sandbox_frame_ancestors"`
	// ViewPageURL is the base address of the view page (the viewer
	// component). Live view links are <view_page_url>/view/<ref>. Empty
	// turns Live View off.
	ViewPageURL string `yaml:"view_page_url"`
	// Internal is the listener for the view page's backend and for
	// administration. It is never routed by the public gateway.
	Internal Internal `yaml:"internal"`
	// MCP configures the MCP entrance.
	MCP MCP `yaml:"mcp"`
}

// Internal is the internal listener (docs/architecture.zh.md §6.2, §8.1).
type Internal struct {
	// Addr is the listen address, for example "[::]:8443". Empty: off.
	Addr string `yaml:"addr"`
	// CertFile and KeyFile are the server certificate. ClientCAFile is the CA
	// that signs the certificates of allowed clients; a client certificate
	// is required.
	CertFile     string `yaml:"cert_file"`
	KeyFile      string `yaml:"key_file"`
	ClientCAFile string `yaml:"client_ca_file"`
	// AllowedClientNames are the certificate subject common names or DNS
	// names allowed to call. Empty: any certificate of the CA.
	AllowedClientNames []string `yaml:"allowed_client_names"`
}

// MCP configures the MCP entrance.
type MCP struct {
	// ProtocolVersions are the MCP protocol versions accepted, newest first.
	// Default: ["2026-07-28"]. Whether third-party clients support that
	// version is unverified (docs/architecture.zh.md §12, item 12); an
	// operator who needs an older client adds its version here, for example
	// "2025-11-25". A version before 2026-07-28 turns on the older
	// initialize handshake for clients that ask for it; the entrance stays
	// stateless either way.
	ProtocolVersions []string `yaml:"protocol_versions"`
	// MaxRequestBytes is the largest request body accepted. Default: 4 MiB.
	MaxRequestBytes int64 `yaml:"max_request_bytes"`
	// CallTimeout bounds one tools/call in addition to the deadline of the
	// request itself. Default: none.
	CallTimeout Duration `yaml:"call_timeout"`
}

// DefaultMCPProtocolVersion is the only MCP protocol version accepted unless
// the operator lists others.
const DefaultMCPProtocolVersion = "2026-07-28"

// DefaultMCPMaxRequestBytes is the request body limit of the MCP entrance.
const DefaultMCPMaxRequestBytes = 4 << 20

// Versions returns the accepted protocol versions, newest first, without
// duplicates. It is never empty.
func (m MCP) Versions() []string {
	if len(m.ProtocolVersions) == 0 {
		return []string{DefaultMCPProtocolVersion}
	}

	out := slices.Clone(m.ProtocolVersions)
	slices.Sort(out)
	slices.Reverse(out)

	return slices.Compact(out)
}

// BodyLimit returns the request body limit in bytes.
func (m MCP) BodyLimit() int64 {
	if m.MaxRequestBytes <= 0 {
		return DefaultMCPMaxRequestBytes
	}

	return m.MaxRequestBytes
}

// Validate checks the section. A protocol version is a date, YYYY-MM-DD.
func (m MCP) Validate() error {
	var errs []error

	for _, v := range m.ProtocolVersions {
		_, err := time.Parse(time.DateOnly, v)
		if err != nil {
			errs = append(errs, fmt.Errorf("server.mcp.protocol_versions: %q is not a date such as %q",
				v, DefaultMCPProtocolVersion))
		}
	}

	if m.MaxRequestBytes < 0 {
		errs = append(errs, errors.New("server.mcp.max_request_bytes must not be negative"))
	}

	if m.CallTimeout < 0 {
		errs = append(errs, errors.New("server.mcp.call_timeout must not be negative"))
	}

	return errors.Join(errs...)
}

func (s *Server) validate() error {
	errs := []error{s.MCP.Validate()}

	pub, err := httpsURL("server.public_url", s.PublicURL)
	if err != nil {
		errs = append(errs, err)
	}

	if s.ViewPageURL != "" {
		_, err = httpsURL("server.view_page_url", s.ViewPageURL)
		if err != nil {
			errs = append(errs, err)
		}
	}

	if s.SandboxDomain != "" && pub != nil {
		host := pub.Hostname()
		if s.SandboxDomain == host || strings.HasSuffix(s.SandboxDomain, "."+host) ||
			strings.HasSuffix(host, "."+s.SandboxDomain) {
			errs = append(errs, fmt.Errorf(
				"server.sandbox_domain %q must be a domain separate from %q", s.SandboxDomain, host))
		}
	}

	errs = append(errs, s.validateSandboxSuffix(pub))
	errs = append(errs, s.validateSandboxFrameAncestors())

	in := s.Internal
	if in.Addr != "" && (in.CertFile == "" || in.KeyFile == "" || in.ClientCAFile == "") {
		errs = append(errs, errors.New(
			"server.internal: cert_file, key_file and client_ca_file are required when addr is set"))
	}

	return errors.Join(errs...)
}

// validateSandboxFrameAncestors accepts origins only: what is written here
// goes into a response header of every port.
func (s *Server) validateSandboxFrameAncestors() error {
	if len(s.SandboxFrameAncestors) == 0 {
		return nil
	}

	var errs []error

	if !s.SandboxHosts().Enabled() {
		errs = append(errs, errors.New(
			"server.sandbox_frame_ancestors needs sandbox_domain or sandbox_suffix: there is no port to embed"))
	}

	for _, origin := range s.SandboxFrameAncestors {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" ||
			u.Fragment != "" || u.Opaque != "" || strings.ContainsAny(origin, "*;, \t\r\n'\"") ||
			origin != strings.ToLower(origin) {
			errs = append(errs, fmt.Errorf(
				"server.sandbox_frame_ancestors: %q must be an origin like \"https://console.example.com\": lower case, no path, no wildcard",
				origin))

			continue
		}

		local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "[::1]" || u.Hostname() == "::1"
		if u.Scheme != "https" && (u.Scheme != "http" || !local) {
			errs = append(errs, fmt.Errorf(
				"server.sandbox_frame_ancestors: %q must be https (http only for localhost)", origin))
		}
	}

	return errors.Join(errs...)
}

// sandboxSuffixFormat is "-", a label part, and a parent domain.
var sandboxSuffixFormat = regexp.MustCompile(`^-[a-z0-9-]+(\.[a-z0-9-]+)+$`)

// maxSandboxSuffixLabel is how long the first label of a suffix may be,
// its "-" included: a DNS label holds 63 characters, of which a port and a
// box id take up to 5 + 1 + 32.
const maxSandboxSuffixLabel = 63 - (5 + 1 + 32)

func (s *Server) validateSandboxSuffix(pub *url.URL) error {
	if s.SandboxSuffix == "" {
		return nil
	}

	var errs []error

	if s.SandboxDomain != "" {
		errs = append(errs, errors.New("server: set sandbox_domain or sandbox_suffix, not both"))
	}

	if !sandboxSuffixFormat.MatchString(s.SandboxSuffix) {
		return errors.Join(append(errs, fmt.Errorf(
			"server.sandbox_suffix %q must look like \"-abx.example.com\": lower case, \"-\", a label part, a domain",
			s.SandboxSuffix))...)
	}

	if label, _, _ := strings.Cut(s.SandboxSuffix, "."); len(label) > maxSandboxSuffixLabel {
		errs = append(errs, fmt.Errorf(
			"server.sandbox_suffix: %q is longer than %d characters, which leaves no room for a port and a box id in one DNS label",
			label, maxSandboxSuffixLabel))
	}

	hosts := map[string]string{"server.view_page_url": s.ViewPageURL}
	if pub != nil {
		hosts["server.public_url"] = pub.Hostname()
	}

	for key, v := range hosts {
		host := v
		if u, err := url.Parse(v); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		}

		if strings.HasSuffix(strings.ToLower(host), s.SandboxSuffix) {
			errs = append(errs, fmt.Errorf(
				"%s: host %q ends with server.sandbox_suffix %q; it would be served as a box", key, host, s.SandboxSuffix))
		}
	}

	return errors.Join(errs...)
}

// httpsURL checks that v is an absolute https URL without query or fragment.
// http is accepted for localhost only, for local runs.
func httpsURL(key, v string) (*url.URL, error) {
	if v == "" {
		return nil, fmt.Errorf("%s is required", key)
	}

	u, err := url.Parse(v)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}

	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
	if u.Host == "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && (u.Scheme != "http" || !local)) {
		return nil, fmt.Errorf("%s: %q must be an https URL without query or fragment", key, v)
	}

	return u, nil
}
