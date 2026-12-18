package app_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ti/common-go/grpcmux"

	"github.com/aws300/agentbox/backend/internal/app"
	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/tools/box/runtime"
)

// TestE2BSDK runs the official, unmodified E2B SDK against a real agentbox
// server (docs/architecture.zh.md §12 item 17): create a sandbox, run
// commands, write, read, list and remove files, kill. The SDK is given only
// what a user gives it: E2B_DOMAIN and, as its API key, an agentbox access
// token. It is skipped unless the SDK is named:
//
//	AGENTBOX_E2B_PYTHON     a Python interpreter with the package e2b
//	                        (python -m venv v && v/bin/pip install e2b)
//	AGENTBOX_E2B_NODE_DIR   a directory with the npm package e2b installed
//	                        (npm install e2b), to run testdata/e2b_sdk.mjs
//
// and one box backend is chosen:
//
//	AGENTBOX_BOXD_URL, AGENTBOX_BOXD_CONTRACT_URL
//	                        a local boxd (images/base): no AWS at all
//	AGENTBOX_LIVE=1 AGENTBOX_LIVE_RUNTIME_ARN=...
//	                        a real Runtime v2 built from images/base; with
//	                        AGENTBOX_LIVE_BOXD_OLD=1 when its image is older
//	                        than boxd 0.3.0 (no environment variables)
//
// The SDK only speaks HTTPS to https://api.<domain> and
// https://49983-<sandbox id>.<domain>, on port 443. The test therefore
// terminates TLS itself on AGENTBOX_E2B_TLS_ADDR (default ":443", which the
// process must be allowed to bind) with a throwaway certificate authority
// the SDK is told to trust, and needs a domain every name under which
// resolves to this machine: AGENTBOX_E2B_DOMAIN, default "abx.localtest.me"
// (a public wildcard record for 127.0.0.1 and ::1; it needs a resolver).
func TestE2BSDK(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	python, nodeDir := os.Getenv("AGENTBOX_E2B_PYTHON"), os.Getenv("AGENTBOX_E2B_NODE_DIR")
	if python == "" && nodeDir == "" {
		t.Skip("set AGENTBOX_E2B_PYTHON or AGENTBOX_E2B_NODE_DIR to run the official E2B SDK")
	}

	domain := os.Getenv("AGENTBOX_E2B_DOMAIN")
	if domain == "" {
		domain = "abx.localtest.me"
	}

	arn := os.Getenv("AGENTBOX_LIVE_RUNTIME_ARN")
	// oldImage: the runtime's image has a boxd before 0.3.0, which cannot
	// take environment variables; the scripts then create without any and
	// check that a creation with some is refused.
	oldImage := false

	switch boxd := os.Getenv("AGENTBOX_BOXD_URL"); {
	case boxd != "":
		app.SetRuntimeOptions(runtime.WithLocalDaemon(boxd, os.Getenv("AGENTBOX_BOXD_CONTRACT_URL")))
		t.Cleanup(func() { app.SetRuntimeOptions() })

		arn = "arn:aws:bedrock-agentcore:us-west-2:000000000000:runtime/local-boxd"

		t.Logf("box backend: the local boxd at %s", boxd)
	case os.Getenv("AGENTBOX_LIVE") == "1" && arn != "":
		oldImage = os.Getenv("AGENTBOX_LIVE_BOXD_OLD") == "1"
		t.Logf("box backend: the real Runtime v2 %s (image older than boxd 0.3.0: %v)", arn, oldImage)
	default:
		t.Skip("set AGENTBOX_BOXD_URL (a local boxd) or AGENTBOX_LIVE=1 with AGENTBOX_LIVE_RUNTIME_ARN")
	}

	is := newIssuer(t)
	base, httpAddr := startE2B(t, is, domain, arn)
	caFile := tlsFront(t, domain, httpAddr)

	run := func(name string, cmd *exec.Cmd) {
		t.Helper()

		var extra []string
		if oldImage {
			extra = append(extra, "AGENTBOX_E2B_NO_ENVS=1")
		}

		runE2BScript(t, name, cmd, domain, is.userToken(t, base, "alice", "box:use"), caFile, extra...)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()

	if python != "" {
		script, err := filepath.Abs(filepath.Join("testdata", "e2b_sdk.py"))
		if err != nil {
			t.Fatal(err)
		}

		// -I: the interpreter imports nothing from the working directory.
		run("python", exec.CommandContext(ctx, python, "-I", script))
	}

	if nodeDir != "" {
		script, err := os.ReadFile(filepath.Join("testdata", "e2b_sdk.mjs"))
		if err != nil {
			t.Fatal(err)
		}

		// Node resolves the package from the script's directory.
		copied := filepath.Join(nodeDir, "agentbox_e2b_sdk.mjs")
		if err = os.WriteFile(copied, script, 0o600); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = os.Remove(copied) })

		cmd := exec.CommandContext(ctx, "node", copied)
		cmd.Dir = nodeDir
		run("node", cmd)
	}
}

// runE2BScript runs one SDK script and reports its steps. The script is given
// only what a user gives the SDK: E2B_DOMAIN and, as its API key, an agentbox
// access token (agentbox verifies it as a JWT; it lives five minutes, and so
// do the sandbox tokens), plus the certificate authority of the test's TLS
// front. It prints one JSON object per step; a failed step fails the test
// unless the script marked it "extra".
func runE2BScript(t *testing.T, name string, cmd *exec.Cmd, domain, token, caFile string, extra ...string) {
	t.Helper()

	cmd.Env = append(os.Environ(),
		"E2B_DOMAIN="+domain,
		"E2B_API_KEY="+token,
		"SSL_CERT_FILE="+caFile,
		"NODE_EXTRA_CA_CERTS="+caFile,
	)
	cmd.Env = append(cmd.Env, extra...)

	var stderr bytes.Buffer

	cmd.Stderr = &stderr

	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}

	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 1<<20)

	for sc.Scan() {
		var step struct {
			Step  string `json:"step"`
			OK    bool   `json:"ok"`
			Extra bool   `json:"extra"`
			Error string `json:"error"`
		}

		line := sc.Text()
		if json.Unmarshal([]byte(line), &step) != nil || step.Step == "" {
			t.Logf("%s: %s", name, line)

			continue
		}

		switch {
		case step.OK:
			t.Logf("%s: ok    %s", name, line)
		case step.Extra:
			t.Logf("%s: EXTRA FAILED (outside the declared subset) %s", name, line)
		default:
			t.Errorf("%s: FAILED %s", name, line)
		}
	}

	if err = cmd.Wait(); err != nil {
		t.Errorf("%s: %v\n%s", name, err, stderr.String())
	}
}

// TestE2BDesktopSDK runs the official, unmodified E2B Desktop SDKs against a
// real agentbox server and a box of the desktop environment (images/desktop):
// create (the SDK starts Xvfb and Xfce itself), the mouse and keyboard
// methods, the screenshot, the stream. It is skipped unless one SDK is named
//
//	AGENTBOX_E2B_DESKTOP_PYTHON    a Python interpreter with the package
//	                               e2b-desktop (pip install e2b-desktop)
//	AGENTBOX_E2B_DESKTOP_NODE_DIR  a directory with the npm package
//	                               @e2b/desktop installed, to run
//	                               testdata/e2b_desktop_sdk.mjs
//
// and
//
//	AGENTBOX_LIVE=1 AGENTBOX_LIVE_DESKTOP_ARN=...
//	                               a real Runtime v2 built from images/desktop,
//	                               allowedPorts 8000 and 8081
//
// are set. TLS and the domain are as in TestE2BSDK. The check of the stream's
// key needs single DES: the openssl command with its legacy provider for
// Python, `node --openssl-legacy-provider` for JavaScript.
func TestE2BDesktopSDK(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	python, nodeDir := os.Getenv("AGENTBOX_E2B_DESKTOP_PYTHON"), os.Getenv("AGENTBOX_E2B_DESKTOP_NODE_DIR")
	if python == "" && nodeDir == "" {
		t.Skip("set AGENTBOX_E2B_DESKTOP_PYTHON or AGENTBOX_E2B_DESKTOP_NODE_DIR to run the official E2B Desktop SDK")
	}

	arn := liveSkip(t, "AGENTBOX_LIVE_DESKTOP_ARN")

	domain := os.Getenv("AGENTBOX_E2B_DOMAIN")
	if domain == "" {
		domain = "abx.localtest.me"
	}

	is := newIssuer(t)
	base, httpAddr := startE2B(t, is, domain, arn)
	caFile := tlsFront(t, domain, httpAddr)

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()

	if python != "" {
		script, err := filepath.Abs(filepath.Join("testdata", "e2b_desktop_sdk.py"))
		if err != nil {
			t.Fatal(err)
		}

		// -I: the interpreter imports nothing from the working directory.
		runE2BScript(t, "python", exec.CommandContext(ctx, python, "-I", script),
			domain, is.userToken(t, base, "alice", "box:use"), caFile)
	}

	if nodeDir != "" {
		script, err := os.ReadFile(filepath.Join("testdata", "e2b_desktop_sdk.mjs"))
		if err != nil {
			t.Fatal(err)
		}

		// Node resolves the package from the script's own directory.
		copied := filepath.Join(nodeDir, "agentbox_e2b_desktop_sdk.mjs")
		if err = os.WriteFile(copied, script, 0o600); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = os.Remove(copied) })

		cmd := exec.CommandContext(ctx, "node", "--openssl-legacy-provider", copied)
		cmd.Dir = nodeDir
		runE2BScript(t, "node", cmd, domain, is.userToken(t, base, "alice", "box:use"), caFile)
	}
}

// startE2B runs the server with one boxd environment behind the E2B templates
// "base" and "desktop" (the default template of the E2B Desktop SDK) and
// returns its base URL and its HTTP address.
func startE2B(t *testing.T, is *issuer, domain, arn string) (string, string) {
	t.Helper()

	httpAddr := freeAddr(t)
	base := "http://" + strings.Replace(httpAddr, "127.0.0.1", "localhost", 1)

	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-west-2"
	}

	ab, err := config.Parse(fmt.Appendf(nil, `
server:
  public_url: %q
  sandbox_domain: %q
issuers:
  - name: local
    issuer: %q
    discovery: %q
    algorithms: [ES256]
    max_token_ttl: 1h
    access_token: {typ: [at+jwt], absent: [at_hash, cnf.jkt]}
    partition: [project_id]
    owner: {subject: sub, actor: act.sub}
    principal_kinds:
      user: {absent: [act]}
      delegated: {equals: {act.kind: agent}, required: [act.sub]}
    aws_tags: {Project: project_id}
policy: {inline: %q}
relay: {dev_key: true, algorithm: RS256}
aws: {region: %q, credential_mode: ambient}
environments:%s
e2b:
  enabled: true
  templates: {base: tools, desktop: tools}
  envd_version: "0.5.7"
quotas: {max_boxes: 10}
`, base, domain, is.URL, is.URL+"/.well-known/openid-configuration", livePolicy, region,
		liveRuntimeEnv("tools", arn, "boxd", false)))
	if err != nil {
		t.Fatal(err)
	}

	cfg := app.DefaultConfig()

	gs, err := app.New(context.Background(), &cfg, ab,
		grpcmux.WithHTTPAddr(httpAddr), grpcmux.WithGrpcAddr(freeAddr(t)), grpcmux.WithMetricsAddr(freeAddr(t)))
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = gs.Run() }()

	for range 100 {
		res, err := http.Get(base + "/healthz") //nolint:noctx // a probe in a test
		if err == nil {
			_ = res.Body.Close()

			if res.StatusCode == http.StatusOK {
				return base, httpAddr
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatal("the server did not become healthy")

	return "", ""
}

// tlsFront terminates TLS for *.domain in front of the server, as the
// gateway of a deployment does, and returns the file of the certificate
// authority to trust.
func tlsFront(t *testing.T, domain, backend string) string {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "agentbox test CA"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	// The parsed form has the key identifier the leaf must name.
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: domain},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{domain, "*." + domain},
	}

	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	caFile := filepath.Join(t.TempDir(), "ca.pem")

	err = os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: backend})
			pr.Out.Host = pr.In.Host
		},
		FlushInterval: -1,
	}

	srv := &http.Server{
		Handler:           proxy,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		},
	}

	addr := os.Getenv("AGENTBOX_E2B_TLS_ADDR")
	if addr == "" {
		addr = ":443"
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", addr)
	if err != nil {
		t.Skipf("cannot listen on %s for the SDK's HTTPS: %v", addr, err)
	}

	go func() { _ = srv.ServeTLS(ln, "", "") }()

	t.Cleanup(func() { _ = srv.Close() })

	return caFile
}

// TestE2BDataPlaneRouting checks, on the real server and without AWS, that
// the envd port of a sandbox host is served by the E2B data plane only: no
// JWT, ticket or missing credential reaches the ports proxy or the daemon
// through it.
func TestE2BDataPlaneRouting(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	const domain = "boxes.test"

	is := newIssuer(t)
	base, _ := startE2B(t, is, domain, "arn:aws:bedrock-agentcore:us-west-2:000000000000:runtime/none")
	jwt := is.userToken(t, base, "alice", "box:use")
	boxID := strings.Repeat("ab", 16)

	send := func(host, path string, header map[string]string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}

		req.Host = host

		for k, v := range header {
			req.Header.Set(k, v)
		}

		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = res.Body.Close() }()

		var body struct {
			Message string `json:"message"`
		}

		_ = json.NewDecoder(res.Body).Decode(&body)

		return res.StatusCode, body.Message
	}

	envd := "49983-" + boxID + "." + domain

	for name, header := range map[string]map[string]string{
		"nothing":              nil,
		"a JWT":                {"Authorization": "Bearer " + jwt},
		"a JWT as the API key": {"X-API-Key": jwt},
		"an unknown token":     {"X-Access-Token": strings.Repeat("0", 64)},
		"a JWT as the token":   {"X-Access-Token": jwt},
	} {
		for _, path := range []string{"/health", "/init", "/shell", "/process.Process/Start", "/files?path=a"} {
			code, msg := send(envd, path, header)
			if code != http.StatusUnauthorized || strings.Contains(msg, "port") {
				t.Errorf("%s, %s: %d %q, want the data plane's 401", name, path, code, msg)
			}
		}
	}

	// A ticket does not open it either.
	if code, _ := send(envd, "/health?ticket="+strings.Repeat("0", 64), nil); code != http.StatusUnauthorized {
		t.Errorf("a ticket on the envd port: %d", code)
	}

	// A declared port with a bad traffic token is refused, not served as an
	// anonymous request; without the header it is the ports proxy's 401.
	if code, _ := send("8081-"+boxID+"."+domain, "/", map[string]string{"e2b-traffic-access-token": "nope"}); code != http.StatusUnauthorized {
		t.Errorf("a bad traffic token: %d", code)
	}

	if code, _ := send("8081-"+boxID+"."+domain, "/", nil); code != http.StatusUnauthorized {
		t.Errorf("a port without credentials: %d", code)
	}

	// With a JWT, the ports proxy answers for a declared port; the daemon's
	// own port and the envd port are not ports of a box.
	for _, port := range []string{"8000", "8081"} {
		if code, _ := send(port+"-"+boxID+"."+domain, "/", map[string]string{"Authorization": "Bearer " + jwt}); code != http.StatusNotFound {
			t.Errorf("port %s of a box that does not exist: %d", port, code)
		}
	}
}
