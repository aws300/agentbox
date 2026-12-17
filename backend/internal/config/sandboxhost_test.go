package config_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/aws300/agentbox/backend/internal/config"
)

const hostBoxID = "0123456789abcdef0123456789abcdef"

func TestHostPatternBothForms(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		server config.Server
		host   string
	}{
		"domain": {config.Server{SandboxDomain: "Sandbox.Example.net"}, "8081-" + hostBoxID + ".sandbox.example.net"},
		"suffix": {config.Server{SandboxSuffix: "-abx.example.com"}, "8081-" + hostBoxID + "-abx.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := tc.server.SandboxHosts()
			if !p.Enabled() {
				t.Fatal("the pattern is off")
			}

			if got := p.Format(8081, hostBoxID); got != tc.host {
				t.Fatalf("Format = %q, want %q", got, tc.host)
			}

			// What Format builds parses back, in any case and with a port.
			for _, host := range []string{tc.host, strings.ToUpper(tc.host), tc.host + ":443", strings.ToUpper(tc.host) + ":8443"} {
				port, id, ok := p.Parse(host)
				if !ok || port != 8081 || id != hostBoxID {
					t.Errorf("Parse(%q) = %d, %q, %v", host, port, id, ok)
				}

				if !p.Covers(host) {
					t.Errorf("Covers(%q) = false", host)
				}
			}

			if port, _, ok := p.Parse(strings.Replace(tc.host, "8081", "65535", 1)); !ok || port != 65535 {
				t.Errorf("the highest port: %d, %v", port, ok)
			}

			tail := strings.TrimPrefix(tc.host, "8081-"+hostBoxID)

			for _, host := range []string{
				"",
				tail,
				strings.TrimPrefix(tail, "."),
				tc.host + ".",                    // a trailing dot
				tc.host + ".evil.com",            // the pattern as a prefix
				tc.host + ":",                    // an empty port
				tc.host + ":https",               // not a port
				tc.host + ":443:443",             // two ports
				"x" + tc.host,                    // not a port number
				"x." + tc.host,                   // an extra label
				"-" + tc.host,                    //
				"08081-" + hostBoxID + tail,      // a leading zero
				"0-" + hostBoxID + tail,          // port zero
				"65536-" + hostBoxID + tail,      // above the highest port
				"123456-" + hostBoxID + tail,     // six digits
				"8081-" + hostBoxID[:31] + tail,  // a short box id
				"8081-" + hostBoxID + "0" + tail, // a long box id
				"8081-" + strings.Replace(hostBoxID, "f", "g", 1) + tail, // not hexadecimal
				"8081_" + hostBoxID + tail,                               //
				"8081-" + hostBoxID + "-" + tail,                         //
				"8081-" + hostBoxID + strings.Replace(tail, ".", "x", 1), // the dot is a dot
				" 8081-" + hostBoxID + tail,                              //
				"8081-" + hostBoxID + tail + " ",                         //
				"8081-" + hostBoxID + tail + "/",                         //
				"8081-" + hostBoxID + "\n" + tail,                        //
				"8081-" + hostBoxID + ".other.example",                   //
			} {
				if port, id, ok := p.Parse(host); ok {
					t.Errorf("Parse(%q) accepted: %d %q", host, port, id)
				}
			}

			// The published regular expression agrees with Parse.
			re := regexp.MustCompile(p.Regexp())
			if !re.MatchString(tc.host) || re.MatchString(tc.host+".evil.com") || re.MatchString("x"+tc.host) ||
				re.MatchString(strings.Replace(tc.host, ".", "x", 1)) {
				t.Errorf("Regexp %q disagrees with Parse", p.Regexp())
			}
		})
	}
}

func TestHostPatternForms(t *testing.T) {
	t.Parallel()

	suffix := (&config.Server{SandboxSuffix: "-abx.example.com"}).SandboxHosts()
	domain := (&config.Server{SandboxDomain: "example.com"}).SandboxHosts()

	// Each form refuses the other's hosts, and hostile look-alikes.
	for _, host := range []string{
		"8000-" + hostBoxID + ".example.com",
		"8000-" + hostBoxID + "-abx.example.com.evil.com",
		"x8000-" + hostBoxID + "-abx.example.com",
		"8000-" + hostBoxID + "-abx.example.com.",
		"8000-" + hostBoxID + "-abxxexample.com",
		"8000-" + hostBoxID + "-abx-example.com",
		"8000-" + hostBoxID + "abx.example.com",
		"evil.com/8000-" + hostBoxID + "-abx.example.com",
	} {
		if _, _, ok := suffix.Parse(host); ok {
			t.Errorf("the suffix form accepted %q", host)
		}
	}

	if _, _, ok := domain.Parse("8000-" + hostBoxID + "-abx.example.com"); ok {
		t.Error("the domain form accepted a suffix host")
	}

	if port, id, ok := suffix.Parse("8000-" + strings.ToUpper(hostBoxID) + "-ABX.EXAMPLE.COM"); !ok || port != 8000 || id != hostBoxID {
		t.Errorf("upper case: %d %q %v", port, id, ok)
	}

	// Covers is wider than Parse: such hosts never reach the main domain.
	if !suffix.Covers("anything-abx.example.com") || suffix.Covers("agentbox.example.com") || suffix.Covers("abx.example.com") {
		t.Error("Covers of the suffix form")
	}

	if got := suffix.Regexp(); got != `^[1-9][0-9]{0,4}-[0-9a-f]{32}-abx\.example\.com$` {
		t.Errorf("Regexp = %q", got)
	}

	var off config.HostPattern
	if off.Enabled() || off.Covers("8000-"+hostBoxID+".") || off.Format(8000, hostBoxID) != "" || off.Regexp() != "" {
		t.Error("the zero pattern must match and build nothing")
	}

	if _, _, ok := off.Parse("8000-" + hostBoxID); ok {
		t.Error("the zero pattern parsed a host")
	}
}

func TestSandboxSuffixValidation(t *testing.T) {
	t.Parallel()

	parse := func(server string) error {
		_, err := config.Parse([]byte("server: {public_url: https://agentbox.example.com, " + server + "}\n"))

		return err
	}

	for _, ok := range []string{
		`sandbox_suffix: "-abx.example.com"`,
		`sandbox_suffix: "-a.example.co.uk"`,
		`sandbox_suffix: "-abx.example.com", view_page_url: https://view.example.com`,
		`sandbox_suffix: "-` + strings.Repeat("a", 24) + `.example.com"`, // 25 with the hyphen: 63 in all
		`sandbox_domain: sandbox.example.net`,
	} {
		if err := parse(ok); err != nil && strings.Contains(err.Error(), "sandbox") {
			t.Errorf("%s: %v", ok, err)
		}
	}

	for bad, want := range map[string]string{
		`sandbox_suffix: "abx.example.com"`:                                                "must look like",
		`sandbox_suffix: ".example.com"`:                                                   "must look like",
		`sandbox_suffix: "-.example.com"`:                                                  "must look like",
		`sandbox_suffix: "-abx"`:                                                           "must look like",
		`sandbox_suffix: "-ABX.example.com"`:                                               "must look like",
		`sandbox_suffix: "-abx.example.com."`:                                              "must look like",
		`sandbox_suffix: "-abx.example.com/x"`:                                             "must look like",
		`sandbox_suffix: "-abx.example.com", sandbox_domain: sandbox.example.net`:          "not both",
		`sandbox_suffix: "-` + strings.Repeat("a", 25) + `.example.com"`:                   "longer than",
		`sandbox_suffix: "-box.example.com", view_page_url: https://view-box.example.com`:  "server.view_page_url",
		`sandbox_suffix: "-agentbox.example.com"`:                                          "", // unrelated to the public host: fine
		`sandbox_suffix: "-x.example.com", view_page_url: https://VIEW-X.example.com/page`: "server.view_page_url",
	} {
		err := parse(bad)

		if want == "" {
			if err != nil && strings.Contains(err.Error(), "sandbox_suffix") {
				t.Errorf("%s: %v", bad, err)
			}

			continue
		}

		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want an error with %q, got %v", bad, want, err)
		}
	}

	// The public host itself must not look like a box.
	_, err := config.Parse([]byte(`server: {public_url: "https://agentbox-abx.example.com", sandbox_suffix: "-abx.example.com"}` + "\n"))
	if err == nil || !strings.Contains(err.Error(), "server.public_url") {
		t.Errorf("a public host under the suffix: %v", err)
	}
}

func TestE2BNeedsTheSandboxDomain(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Server: config.Server{PublicURL: "https://agentbox.example.com", SandboxSuffix: "-abx.example.com"},
		E2B:    config.E2B{Enabled: true},
	}

	err := cfg.E2B.CheckReferences(cfg)
	if err == nil || !strings.Contains(err.Error(), "sandbox_suffix cannot serve the E2B SDK") {
		t.Fatalf("e2b with only a suffix: %v", err)
	}

	cfg.Server = config.Server{PublicURL: "https://agentbox.example.com", SandboxDomain: "sandbox.example.net"}

	if err = cfg.E2B.CheckReferences(cfg); err != nil && strings.Contains(err.Error(), "sandbox") {
		t.Fatalf("e2b with a sandbox domain: %v", err)
	}
}

func TestSandboxFrameAncestorsValidation(t *testing.T) {
	t.Parallel()

	parse := func(server string) (*config.Config, error) {
		return config.Parse([]byte("server: {public_url: https://agentbox.example.com, " + server + "}\n"))
	}

	for _, ok := range []string{
		`sandbox_suffix: "-abx.example.com", sandbox_frame_ancestors: ["https://console.example.com"]`,
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["https://a.example.com", "https://b.example.com:8443"]`,
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["http://localhost:5173"]`,
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: []`,
	} {
		if _, err := parse(ok); err != nil && strings.Contains(err.Error(), "sandbox_frame_ancestors") {
			t.Errorf("%s: %v", ok, err)
		}
	}

	for bad, want := range map[string]string{
		`sandbox_frame_ancestors: ["https://console.example.com"]`:                                          "needs sandbox_domain or sandbox_suffix",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["console.example.com"]`:             "must be an origin",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["https://console.example.com/"]`:    "must be an origin",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["https://console.example.com/x"]`:   "must be an origin",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["https://*.example.com"]`:           "must be an origin",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["https://a.example.com; x"]`:        "must be an origin",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["https://a.example.com https://b"]`: "must be an origin",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["https://Console.example.com"]`:     "must be an origin",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["https://u@console.example.com"]`:   "must be an origin",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["'self'"]`:                          "must be an origin",
		`sandbox_domain: sandbox.example.net, sandbox_frame_ancestors: ["http://console.example.com"]`:      "must be https",
	} {
		_, err := parse(bad)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", bad, err, want)
		}
	}
}
