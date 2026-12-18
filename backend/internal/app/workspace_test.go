package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ti/common-go/grpcmux"

	"github.com/aws300/agentbox/backend/internal/app"
	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/wsgrant/wsgranttest"
)

const (
	wsTestFileSystem  = "fs-0123456789abcdef0"
	wsTestAccessPoint = "arn:aws:elasticfilesystem:us-west-2:000000000000:access-point/fsap-0123456789abcdef0"
)

// startWorkspace runs the server with an environment "mnt" that has a
// workspace whose grants are signed by signer.
func startWorkspace(t *testing.T, is *issuer, signer func(audience string) *wsgranttest.Signer) (string, *wsgranttest.Signer) {
	t.Helper()

	httpAddr := freeAddr(t)
	base := "http://" + strings.Replace(httpAddr, "127.0.0.1", "localhost", 1)
	sg := signer(base)

	ab, err := config.Parse(fmt.Appendf(nil, `
server: {public_url: %q}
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
policy:
  inline: |
    permit (principal, action in [Action::"box:create", Action::"box:stop"], resource);
relay: {dev_key: true, algorithm: RS256}
aws: {region: us-west-2, credential_mode: ambient}
environments:
  - {name: code, backend: code_interpreter, version: "1", max_session_ttl: 15m}
  - name: mnt
    backend: runtime
    version: "1"
    runtime:
      arn: arn:aws:bedrock-agentcore:us-west-2:000000000000:runtime/none-0000000000
      daemon: boxd
      daemon_port: 8000
      allowed_ports: [8000]
    workspace:
      enabled: true
      file_system_id: %s
      mount_role_arn: arn:aws:iam::000000000000:role/agentbox-workspace-mount
      grant_issuers:
        - {issuer: %q, jwks_uri: %q, audience: %q}
quotas: {max_boxes: 5}
`, base, is.URL, is.URL+"/.well-known/openid-configuration", wsTestFileSystem, sg.Issuer, sg.URL, sg.Audience))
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
				return base, sg
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatal("the server did not become healthy")

	return "", nil
}

// TestWorkspaceGrantRefusalsOverTheWire: what a trusted caller product reads
// when its grant is refused — the Connect code and a message that begins
// with the reason word — through the real server, with real access tokens.
// The binding is checked against the bearer token of the request itself.
// None of these calls reaches AWS: a refusal comes before any credential.
func TestWorkspaceGrantRefusalsOverTheWire(t *testing.T) {
	t.Parallel()

	is := newIssuer(t)
	base, signer := startWorkspace(t, is, func(audience string) *wsgranttest.Signer {
		return wsgranttest.New(t, "https://caller.example.com", audience)
	})

	token := is.token(t, base, "alice", "box:use")
	other := is.token(t, base, "bob", "box:use")
	good := func(tok string) string { return signer.Grant(t, tok, wsTestFileSystem, wsTestAccessPoint) }

	expired := signer.Claims(token, wsTestFileSystem, wsTestAccessPoint, time.Now().Add(-10*time.Minute))
	otherFS := signer.Claims(token, "fs-0fedcba9876543210", wsTestAccessPoint, time.Now())
	otherAud := signer.Claims(token, wsTestFileSystem, wsTestAccessPoint, time.Now())
	otherAud["aud"] = "spiffe://agentx.internal/mcp-rs"

	cases := []struct {
		name, token, env, grant string
		status                  int
		code, word              string
	}{
		{"the environment has no workspace", token, "code", good(token),
			http.StatusBadRequest, "failed_precondition", "workspace_not_enabled"},
		{"a grant issued for another token", token, "mnt", good(other),
			http.StatusForbidden, "permission_denied", "workspace_grant_binding"},
		{"another caller presents a stolen grant", other, "mnt", good(token),
			http.StatusForbidden, "permission_denied", "workspace_grant_binding"},
		{"not a grant", token, "mnt", "abc.def.ghi",
			http.StatusBadRequest, "invalid_argument", "workspace_grant_invalid"},
		{"expired", token, "mnt", signer.Sign(t, expired),
			http.StatusForbidden, "permission_denied", "workspace_grant_expired"},
		{"another file system", token, "mnt", signer.Sign(t, otherFS),
			http.StatusForbidden, "permission_denied", "workspace_grant_scope"},
		{"another audience", token, "mnt", signer.Sign(t, otherAud),
			http.StatusForbidden, "permission_denied", "workspace_grant_audience"},
	}

	for _, tc := range cases {
		body, _ := json.Marshal(map[string]string{"environment": tc.env, "workspaceGrant": tc.grant})

		for _, path := range []string{"/agentbox.v1.BoxService/CreateBox", "/v1/boxes"} {
			res := call(t, http.MethodPost, base+path, tc.token, string(body))

			// Connect answers {"code","message"}; the REST route
			// {"error","errorCode","errorDescription"}.
			var e struct {
				Code        any    `json:"code"`
				Message     string `json:"message"`
				Description string `json:"errorDescription"`
			}

			_ = json.Unmarshal(res.body, &e)

			if e.Message == "" {
				e.Message = e.Description
			}

			if !strings.HasPrefix(e.Message, tc.word+": ") {
				t.Errorf("%s (%s): status %d, body %s; want a message that begins %q",
					tc.name, path, res.status, res.body, tc.word)

				continue
			}

			if path == "/agentbox.v1.BoxService/CreateBox" && (e.Code != tc.code || res.status != tc.status) {
				t.Errorf("%s: status %d code %v, want %d %s", tc.name, res.status, e.Code, tc.status, tc.code)
			}

			// Nothing of the grant or of the token comes back.
			for _, part := range append(strings.Split(tc.grant, "."), tc.token, wsgranttest.TokenHash(tc.token)) {
				if len(part) >= 16 && strings.Contains(string(res.body), part) {
					t.Errorf("%s: the answer quotes the grant or the token: %s", tc.name, res.body)
				}
			}
		}
	}

	// A grant never stands in for authentication.
	body, _ := json.Marshal(map[string]string{"environment": "mnt", "workspaceGrant": good(token)})

	if res := call(t, http.MethodPost, base+"/agentbox.v1.BoxService/CreateBox", "", string(body)); res.status != http.StatusUnauthorized {
		t.Fatalf("no access token: status %d, body %s", res.status, res.body)
	}

	// No box was made by any of it.
	res := call(t, http.MethodPost, base+"/agentbox.v1.BoxService/ListBoxes", token, "{}")
	if res.status != http.StatusOK || strings.Contains(string(res.body), "boxId") {
		t.Fatalf("ListBoxes after the refusals: %d %s", res.status, res.body)
	}
}
