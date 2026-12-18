package boxd_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws300/agentbox/images/base/internal/boxd"
)

// cell is the outcome of one POST /code.
type cell struct {
	status         int
	stdout, stderr string
	exit           struct {
		Code      int     `json:"code"`
		Error     string  `json:"error"`
		Restarted bool    `json:"restarted"`
		Seconds   float64 `json:"seconds"`
	}
	exited bool
	body   string
}

func requirePython(t *testing.T) string {
	t.Helper()

	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}

	return py
}

// runCode posts one cell and reads its events.
func runCode(ctx context.Context, t *testing.T, base string, req map[string]any) cell {
	t.Helper()

	if _, ok := req["language"]; !ok {
		req["language"] = "python"
	}

	if _, ok := req["command"]; !ok {
		req["command"] = []string{requirePython(t)}
	}

	body, _ := json.Marshal(req)

	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/code", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		if ctx.Err() != nil {
			return cell{}
		}

		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	c := cell{status: resp.StatusCode}

	if resp.StatusCode != http.StatusOK {
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		c.body = b.String()

		return c
	}

	if ct := resp.Header.Get("Content-Type"); ct != "application/x-ndjson" {
		t.Fatalf("content type %q", ct)
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 64<<20)

	for sc.Scan() {
		var ev struct {
			Stdout []byte          `json:"stdout"`
			Stderr []byte          `json:"stderr"`
			Exit   json.RawMessage `json:"exit"`
		}

		if err = json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("event %q: %v", sc.Text(), err)
		}

		if c.exited {
			t.Fatalf("an event after the exit: %s", sc.Text())
		}

		c.stdout += string(ev.Stdout)
		c.stderr += string(ev.Stderr)

		if ev.Exit != nil {
			c.exited = true
			_ = json.Unmarshal(ev.Exit, &c.exit)
		}
	}

	return c
}

func py(code string) map[string]any { return map[string]any{"code": code} }

func TestCodeSessionKeepsState(t *testing.T) {
	t.Parallel()
	requirePython(t)

	f := newFixture(t)
	ctx := t.Context()

	c := runCode(ctx, t, f.box.URL, py("import os, sys\nx = 41\nprint('cwd', os.getcwd())\nprint('in', repr(sys.stdin.read()))"))
	if !c.exited || c.exit.Code != 0 || c.stdout != "cwd "+f.root+"\nin ''\n" || c.stderr != "" {
		t.Fatalf("first cell: %+v", c)
	}

	// Variables and imports stay; the value of a last expression is shown.
	c = runCode(ctx, t, f.box.URL, py("os.path.basename(os.getcwd()), x + 1"))
	if c.exit.Code != 0 || c.stdout != "('workspace', 42)\n" {
		t.Fatalf("second cell: %+v", c)
	}

	// The two streams are told apart, also for what a subprocess prints.
	c = runCode(ctx, t, f.box.URL, py(
		"import subprocess\nprint('to-err', file=sys.stderr)\nsubprocess.run(['sh', '-c', 'echo sub-out; echo sub-err >&2'], check=True)\nNone"))
	if c.stdout != "sub-out\n" || c.stderr != "to-err\nsub-err\n" || c.exit.Code != 0 {
		t.Fatalf("streams: %+v", c)
	}

	// An exception: the traceback on standard error, status 1, the state kept.
	c = runCode(ctx, t, f.box.URL, py("print('before')\ny = 1\n1/0"))
	if c.exit.Code != 1 || c.exit.Restarted || c.stdout != "before\n" ||
		!strings.Contains(c.stderr, "ZeroDivisionError: division by zero") ||
		!strings.Contains(c.stderr, "line 3") || !strings.Contains(c.stderr, "1/0") ||
		strings.Contains(c.stderr, "_run") {
		t.Fatalf("exception: %+v", c)
	}

	c = runCode(ctx, t, f.box.URL, py("def ("))
	if c.exit.Code != 1 || !strings.Contains(c.stderr, "SyntaxError") {
		t.Fatalf("syntax error: %+v", c)
	}

	// sys.exit names the status and does not end the session.
	c = runCode(ctx, t, f.box.URL, py("sys.exit(3)"))
	if c.exit.Code != 3 || c.exit.Restarted {
		t.Fatalf("sys.exit: %+v", c)
	}

	c = runCode(ctx, t, f.box.URL, py("print(x, y)"))
	if c.stdout != "41 1\n" {
		t.Fatalf("state after an exception and an exit: %+v", c)
	}

	// clearContext: a new session.
	c = runCode(ctx, t, f.box.URL, map[string]any{"code": "print('x' in globals())", "clearContext": true})
	if c.stdout != "False\n" || c.exit.Code != 0 {
		t.Fatalf("clearContext: %+v", c)
	}

	// Nothing was written into the workspace, and an idle session is not work.
	entries, err := os.ReadDir(f.root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the workspace has %d entries (%v): %v", len(entries), err, entries)
	}

	if got := f.ping(t); got != "Healthy" {
		t.Fatalf("ping with an idle session: %s", got)
	}

	// A file the code writes lands in the workspace.
	c = runCode(ctx, t, f.box.URL, py("open('out.txt', 'w').write('made')"))
	if data, rerr := os.ReadFile(filepath.Join(f.root, "out.txt")); rerr != nil || string(data) != "made" || c.stdout != "4\n" {
		t.Fatalf("file: %q, %v, %+v", data, rerr, c)
	}
}

func TestCodeSessionEnds(t *testing.T) {
	t.Parallel()
	requirePython(t)

	f := newFixture(t)
	ctx := t.Context()

	runCode(ctx, t, f.box.URL, py("x = 1"))

	// A cell over its time is interrupted; the session and its state stay.
	begin := time.Now()

	c := runCode(ctx, t, f.box.URL, map[string]any{"code": "import time\nprint('start')\ntime.sleep(60)", "timeoutSeconds": 1})
	if c.exit.Code != -1 || c.exit.Restarted || !strings.HasPrefix(c.exit.Error, "timed out after 1s") ||
		c.stdout != "start\n" || !strings.Contains(c.stderr, "KeyboardInterrupt") || time.Since(begin) > 10*time.Second {
		t.Fatalf("timeout: %+v after %s", c, time.Since(begin))
	}

	if c = runCode(ctx, t, f.box.URL, py("print(x)")); c.stdout != "1\n" {
		t.Fatalf("state after a timeout: %+v", c)
	}

	// A cell that cannot be interrupted is killed: the state is lost, and said to be.
	c = runCode(ctx, t, f.box.URL, map[string]any{
		"code":           "import signal, time\nsignal.signal(signal.SIGINT, signal.SIG_IGN)\ntime.sleep(60)",
		"timeoutSeconds": 1,
	})
	if c.exit.Code != -1 || !c.exit.Restarted || !strings.Contains(c.exit.Error, "state is lost") {
		t.Fatalf("a cell that ignores the interrupt: %+v", c)
	}

	if c = runCode(ctx, t, f.box.URL, py("print('x' in globals())")); c.stdout != "False\n" {
		t.Fatalf("after a restart: %+v", c)
	}

	// The interpreter ending under a cell: the same.
	c = runCode(ctx, t, f.box.URL, py("x = 2\nprint('bye', flush=True)\nos = __import__('os')\nos._exit(7)"))
	if c.exit.Code != 7 || !c.exit.Restarted || c.stdout != "bye\n" || !strings.Contains(c.exit.Error, "state is lost") {
		t.Fatalf("os._exit: %+v", c)
	}

	if c = runCode(ctx, t, f.box.URL, py("print('x' in globals())")); c.stdout != "False\n" || c.exit.Restarted {
		t.Fatalf("after the interpreter ended: %+v", c)
	}

	// A caller that goes away interrupts its cell; the next one runs at once.
	runCode(ctx, t, f.box.URL, py("x = 3"))

	gone, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	runCode(gone, t, f.box.URL, py("import time\ntime.sleep(60)"))
	cancel()

	begin = time.Now()

	if c = runCode(ctx, t, f.box.URL, py("print(x)")); c.stdout != "3\n" || time.Since(begin) > 5*time.Second {
		t.Fatalf("after a caller went away: %+v after %s", c, time.Since(begin))
	}
}

func TestCodeLimitsAndRefusals(t *testing.T) {
	t.Parallel()
	requirePython(t)

	root := filepath.Join(t.TempDir(), "workspace")

	d, err := boxd.New(boxd.Config{Root: root, CodeOutputLimit: 1000})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(d.BoxHandler())
	t.Cleanup(func() {
		srv.Close()

		_ = d.Close()
	})

	ctx := t.Context()

	// Output over the limit is dropped, the cell goes on and says so.
	const note = "\n[output truncated after 1000 bytes]\n"

	c := runCode(ctx, t, srv.URL, py("print('a' * 5000)\nz = 9"))
	if len(c.stdout) != 1000 || c.stderr != note || c.exit.Code != 0 {
		t.Fatalf("limit: %d bytes of stdout, stderr %q, %+v", len(c.stdout), c.stderr, c.exit)
	}

	// The limit is one for both streams, whichever is read first.
	c = runCode(ctx, t, srv.URL, py("import sys\nprint('a' * 5000)\nprint('b' * 5000, file=sys.stderr)"))

	rest, said := strings.CutSuffix(c.stderr, note)
	if !said || len(c.stdout)+len(rest) != 1000 || strings.Trim(c.stdout, "a") != "" || strings.Trim(rest, "b") != "" {
		t.Fatalf("limit over both streams: %d bytes of stdout, %d of stderr, said %v", len(c.stdout), len(rest), said)
	}

	if c = runCode(ctx, t, srv.URL, py("print(z)")); c.stdout != "9\n" {
		t.Fatalf("after a truncated cell: %+v", c)
	}

	// Output that looks like the end mark of another cell ends nothing.
	c = runCode(ctx, t, srv.URL, py("import sys\n_ = sys.stdout.write('\\x00boxd-cell-end:0000:0\\x00 after')"))
	if !strings.HasSuffix(c.stdout, " after") || c.exit.Code != 0 {
		t.Fatalf("a forged mark: %+v", c)
	}

	for name, tc := range map[string]struct {
		req  map[string]any
		want int
		word string
	}{
		"another language":     {map[string]any{"language": "javascript", "code": "1"}, http.StatusUnprocessableEntity, "language_not_supported"},
		"no interpreter":       {map[string]any{"command": []string{"/nonexistent/python3"}, "code": "1"}, http.StatusUnprocessableEntity, "interpreter_not_available"},
		"no code":              {map[string]any{"code": ""}, http.StatusBadRequest, "code is required"},
		"no command":           {map[string]any{"command": []string{}, "code": "1"}, http.StatusBadRequest, "command is required"},
		"more than a mebibyte": {map[string]any{"code": strings.Repeat("#", 1<<20+1)}, http.StatusBadRequest, "at most"},
	} {
		if c = runCode(ctx, t, srv.URL, tc.req); c.status != tc.want || !strings.Contains(c.body, tc.word) {
			t.Errorf("%s: status %d %s", name, c.status, c.body)
		}
	}
}

// Cells of one box run one after the other, and a running cell is work of
// the box.
func TestCodeCellsRunInTurn(t *testing.T) {
	t.Parallel()
	requirePython(t)

	f := newFixture(t)
	ctx := t.Context()

	runCode(ctx, t, f.box.URL, py("import time\nlog = []"))

	first := make(chan cell, 1)

	go func() { first <- runCode(ctx, t, f.box.URL, py("log.append('a')\ntime.sleep(0.8)\nlog.append('b')")) }()

	for busyBy := time.Now().Add(5 * time.Second); f.ping(t) != "HealthyBusy"; {
		if time.Now().After(busyBy) {
			t.Fatal("a running cell does not keep the session busy")
		}

		time.Sleep(20 * time.Millisecond)
	}

	c := runCode(ctx, t, f.box.URL, py("log.append('c')\nlog"))
	<-first

	if c.stdout != "['a', 'b', 'c']\n" {
		t.Fatalf("order: %+v", c)
	}
}
