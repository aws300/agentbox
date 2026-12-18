package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ti/common-go/grpcmux"

	"github.com/aws300/agentbox/backend/internal/app"
	"github.com/aws300/agentbox/backend/internal/tools/box/runtime"
)

// This file drives ExecuteCode of a boxd environment through the whole
// server and into a real boxd and a real Python: the session that keeps its
// state between the calls of one box.

// codeRun is one ExecuteCode over REST, collected.
type codeRun struct {
	status         int
	stdout, stderr string
	exit           struct {
		ExitCode int    `json:"exitCode"`
		Error    string `json:"error"`
	}
	exited bool
	body   string
}

func executeCode(t *testing.T, base, token, boxID, language, code string, clear bool) codeRun {
	t.Helper()

	body, _ := json.Marshal(map[string]any{"language": language, "code": code, "clearContext": clear})
	r := call(t, http.MethodPost, base+"/v1/boxes/"+boxID+":executeCode", token, string(body))
	out := codeRun{status: r.status, body: string(r.body)}

	for line := range strings.SplitSeq(string(r.body), "\n") {
		var m struct {
			Result struct {
				Event struct {
					Stdout string          `json:"stdout"`
					Stderr string          `json:"stderr"`
					Exit   json.RawMessage `json:"exit"`
				} `json:"event"`
			} `json:"result"`
		}

		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}

		out.stdout += m.Result.Event.Stdout
		out.stderr += m.Result.Event.Stderr

		if m.Result.Event.Exit != nil {
			out.exited = true
			_ = json.Unmarshal(m.Result.Event.Exit, &out.exit)
		}
	}

	return out
}

func TestBoxCode(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}

	if os.Getenv("AWS_ACCESS_KEY_ID") == "" && os.Getenv("AWS_PROFILE") == "" {
		t.Setenv("AWS_ACCESS_KEY_ID", "test-only")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "test-only-not-a-credential")
		t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	}

	boxURL, contractURL := localBoxd(t)

	app.SetRuntimeOptions(runtime.WithLocalDaemon(boxURL, contractURL))
	t.Cleanup(func() { app.SetRuntimeOptions() })

	is := newIssuer(t)
	// workdir ".": the workspace of the daemon, wherever the test put it.
	base := startLiveOn(t, is, fmt.Sprintf(`
  - name: tools
    backend: runtime
    version: "1"
    runtime:
      arn: "arn:aws:bedrock-agentcore:us-west-2:000000000000:runtime/local-boxd"
      qualifier: DEFAULT
      auth: iam
      daemon: boxd
      daemon_port: 8000
      workdir: "."
      allowed_ports: [8000]
      code:
        python: {command: [%q]}
        timeout: 3s
    max_session_ttl: 1h
`, python), fmt.Sprintf("sandbox_domain: %q", liveSandboxDomain), grpcmux.WithGrpcAddr(freeAddr(t)))

	alice := is.token(t, base, "alice", "box:use")
	b := createLiveBox(t, base, alice, "tools", "")

	run := func(code string) codeRun {
		t.Helper()

		r := executeCode(t, base, alice, b.id, "LANGUAGE_PYTHON", code, false)
		if r.status != http.StatusOK || !r.exited {
			t.Fatalf("ExecuteCode: %d %s", r.status, r.body)
		}

		return r
	}

	r := call(t, http.MethodGet, base+"/v1/boxes/"+b.id, alice, "")
	if !strings.Contains(string(r.body), `"executeCode":true`) {
		t.Fatalf("capabilities: %s", r.body)
	}

	// Where commands start is where code starts.
	pwd := call(t, http.MethodPost, base+"/v1/boxes/"+b.id+":executeCommand", alice, `{"command":"pwd -P"}`)

	c := run("import os, sys\nx = 41\nprint(os.path.realpath(os.getcwd()))")
	if c.exit.ExitCode != 0 || c.stderr != "" || !strings.Contains(string(pwd.body), strings.TrimSpace(c.stdout)) ||
		strings.TrimSpace(c.stdout) == "" {
		t.Fatalf("first call: %+v; commands start in %s", c, pwd.body)
	}

	// State across calls: variables and imports; a last expression is shown.
	if c = run("sys.version_info.major, x + 1"); c.stdout != "(3, 42)\n" || c.exit.ExitCode != 0 {
		t.Fatalf("state: %+v", c)
	}

	// Standard error apart; an exception is a traceback there and status 1.
	c = run("print('out')\nprint('err', file=sys.stderr)\nraise ValueError('bad input')")
	if c.stdout != "out\n" || !strings.HasPrefix(c.stderr, "err\nTraceback") ||
		!strings.Contains(c.stderr, "ValueError: bad input") || c.exit.ExitCode != 1 || c.exit.Error != "" {
		t.Fatalf("exception: %+v", c)
	}

	if c = run("sys.exit(4)"); c.exit.ExitCode != 4 {
		t.Fatalf("sys.exit: %+v", c)
	}

	// Text that a chunk boundary would cut is whole.
	if c = run("print('é水😀' * 30000)"); c.stdout != strings.Repeat("é水😀", 30000)+"\n" {
		t.Fatalf("multi-byte output: %d bytes", len(c.stdout))
	}

	// The time limit of the environment interrupts; the state is kept.
	begin := time.Now()

	c = run("import time\ntime.sleep(60)")
	if c.exit.ExitCode != -1 || !strings.HasPrefix(c.exit.Error, "timed out after 3s") || time.Since(begin) > 15*time.Second {
		t.Fatalf("timeout: %+v after %s", c, time.Since(begin))
	}

	if c = run("print(x)"); c.stdout != "41\n" {
		t.Fatalf("state after the timeout: %+v", c)
	}

	// Output beyond the limit of a call is dropped and said to be.
	c = run("sys.stdout.write('y' * (9 << 20))\nNone")
	if len(c.stdout) != 8<<20 || !strings.Contains(c.stderr, "[output truncated after 8388608 bytes]") {
		t.Fatalf("large output: %d bytes, stderr %q", len(c.stdout), c.stderr)
	}

	// Nothing of all this left a file in the working directory.
	ls := call(t, http.MethodGet, base+"/v1/boxes/"+b.id+"/files", alice, "")
	if ls.status != http.StatusOK || strings.Contains(string(ls.body), `"path"`) {
		t.Fatalf("files after the calls: %d %s", ls.status, ls.body)
	}

	// What the code writes is a file of the box, readable through the API.
	run("import json\njson.dump({'n': x}, open('result.json', 'w'))")

	ls = call(t, http.MethodGet, base+"/v1/boxes/"+b.id+"/files", alice, "")
	if !strings.Contains(string(ls.body), `/result.json"`) {
		t.Fatalf("files: %s", ls.body)
	}

	// clear_context starts over.
	if got := executeCode(t, base, alice, b.id, "LANGUAGE_PYTHON", "print('x' in globals())", true); got.stdout != "False\n" {
		t.Fatalf("clear_context: %+v", got)
	}

	// Another language is refused with its word, before anything runs.
	got := executeCode(t, base, alice, b.id, "LANGUAGE_JAVASCRIPT", "console.log(1)", false)
	if got.status == http.StatusOK || !strings.Contains(got.body, "language_not_supported") {
		t.Fatalf("javascript: %d %s", got.status, got.body)
	}

	// The tool an agent has for it.
	res, err := mcpSession(t, base, alice).CallTool(context.Background(), &sdk.CallToolParams{
		Name:      "box_execute_code",
		Arguments: map[string]any{"box_id": b.id, "code": "x = 6\nx * 7"},
	})
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("box_execute_code: %v %+v", err, res)
	}

	if text, ok := res.Content[0].(*sdk.TextContent); !ok || !strings.Contains(text.Text, "42") {
		t.Fatalf("box_execute_code: %+v", res.Content[0])
	}
}

// TestLiveCode runs code in a box of a real runtime whose image has Python
// (images/base 0.8.0 or later). AGENTBOX_LIVE_CODE=1 with the variables of
// live_runtime_test.go; AGENTBOX_LIVE_CODE_DATA=1 when the image is the data
// variant, for the packages and a chart.
func TestLiveCode(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	arn := liveSkip(t, "AGENTBOX_LIVE_RUNTIME_ARN")

	if os.Getenv("AGENTBOX_LIVE_CODE") != "1" {
		t.Skip("set AGENTBOX_LIVE_CODE=1 when the image of the runtime has boxd 0.8.0 and python3")
	}

	env := func(name, timeout string) string {
		return fmt.Sprintf(`
  - name: %s
    backend: runtime
    version: "1"
    runtime:
      arn: %q
      qualifier: DEFAULT
      auth: iam
      daemon: boxd
      daemon_port: 8000
      allowed_ports: [8000]
      code:
        python: {command: [python3]}
        timeout: %s
    max_session_ttl: 1h
`, name, arn, timeout)
	}

	is := newIssuer(t)
	base := startLive(t, is, env("tools", "300s")+env("tools-short", "5s"))
	alice := is.token(t, base, "alice", "box:use")

	b := createLiveBox(t, base, alice, "tools", "")

	run := func(code string) codeRun {
		t.Helper()

		begin := time.Now()

		r := executeCode(t, base, alice, b.id, "LANGUAGE_PYTHON", code, false)
		if r.status != http.StatusOK || !r.exited {
			t.Fatalf("ExecuteCode: %d %s", r.status, r.body)
		}

		t.Logf("MEASURE %.40q: %s, exit %d", code, time.Since(begin).Round(time.Millisecond), r.exit.ExitCode)

		return r
	}

	c := run("import os, sys\nx = 41\nprint(os.getcwd(), os.getuid(), sys.version.split()[0], os.environ.get('MPLBACKEND'))")
	if !strings.HasPrefix(c.stdout, "/workspace 1000 3.") || c.exit.ExitCode != 0 {
		t.Fatalf("first call: %+v", c)
	}

	t.Logf("the interpreter: %s", strings.TrimSpace(c.stdout))

	if c = run("x + 1"); c.stdout != "42\n" {
		t.Fatalf("state: %+v", c)
	}

	if c = run("1/0"); c.exit.ExitCode != 1 || !strings.Contains(c.stderr, "ZeroDivisionError") {
		t.Fatalf("exception: %+v", c)
	}

	if l := b.list("."); strings.Contains(l, `"path"`) {
		t.Errorf("the calls left files in the working directory: %s", l)
	}

	if os.Getenv("AGENTBOX_LIVE_CODE_DATA") == "1" {
		c = run("import numpy as np, pandas as pd, scipy, sklearn, PIL, openpyxl, requests\n" +
			"import matplotlib\nimport matplotlib.pyplot as plt\n" +
			"print(matplotlib.get_backend(), pd.__version__, np.__version__)")
		if c.exit.ExitCode != 0 || !strings.HasPrefix(c.stdout, "Agg ") {
			t.Fatalf("packages: %+v", c)
		}

		t.Logf("packages: %s", strings.TrimSpace(c.stdout))

		c = run("df = pd.DataFrame({'n': np.arange(10), 'sq': np.arange(10) ** 2})\n" +
			"df.plot(x='n', y='sq')\nplt.show()\nplt.savefig('chart.png')\ndf.to_excel('table.xlsx', index=False)\ndf['sq'].sum()")
		if c.exit.ExitCode != 0 || !strings.Contains(c.stdout, "285") {
			t.Fatalf("chart: %+v", c)
		}

		t.Logf("a chart: stdout %q stderr %q", c.stdout, c.stderr)

		got, rr := b.read("chart.png")
		if !bytes.HasPrefix(got, []byte("\x89PNG\r\n")) {
			t.Fatalf("chart.png: status %d, %d bytes", rr.status, len(got))
		}

		t.Logf("chart.png read back: %d bytes", len(got))

		if l := b.list("."); !strings.Contains(l, "table.xlsx") {
			t.Errorf("list: %s", l)
		}
	}

	if got := executeCode(t, base, alice, b.id, "LANGUAGE_PYTHON", "print('x' in globals())", true); got.stdout != "False\n" {
		t.Fatalf("clear_context: %+v", got)
	}

	// The time limit, on a box of its own.
	short := createLiveBox(t, base, alice, "tools-short", "")
	b = short

	run("y = 7")

	c = run("import time\ntime.sleep(120)")
	if c.exit.ExitCode != -1 || !strings.HasPrefix(c.exit.Error, "timed out after 5s") {
		t.Fatalf("timeout: %+v", c)
	}

	if c = run("print(y)"); c.stdout != "7\n" {
		t.Fatalf("state after the timeout: %+v", c)
	}
}
