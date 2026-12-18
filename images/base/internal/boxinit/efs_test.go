package boxinit_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws300/agentbox/images/base/internal/boxinit"
	"github.com/aws300/agentbox/images/base/internal/initwire"
)

// rig is an EFS mounter whose helper, mount table and directories are fakes.
type rig struct {
	efs     *boxinit.EFS
	target  string
	creds   string
	private string

	runs     [][]string
	envs     [][]string
	output   string
	runErr   error
	table    []boxinit.Mount // what the mount table shows after the helper ran
	before   []boxinit.Mount // and before
	ran      bool
	unmounts []string
	kills    int
	started  int
	logs     []string
	// sawCreds is the credentials file as the helper found it.
	sawCreds string
	sawMode  os.FileMode
}

func newRig(t *testing.T) *rig {
	t.Helper()

	dir := t.TempDir()
	r := &rig{target: filepath.Join(dir, "workspace"), creds: filepath.Join(dir, "root", ".aws", "credentials"), private: filepath.Join(dir, "run-efs")}

	err := os.Mkdir(r.target, 0o755)
	if err != nil {
		t.Fatal(err)
	}

	r.table = []boxinit.Mount{{
		Point: r.target, FSType: "nfs4", Source: "127.0.0.1:/", Options: "rw,nosuid,nodev,relatime",
	}}

	r.efs = &boxinit.EFS{
		Target: r.target, Credentials: r.creds, Private: []string{r.private},
		Certificates: filepath.Join(r.private, "*+", "certificate.pem"),
		Run: func(_ context.Context, argv, env []string) ([]byte, error) {
			r.runs = append(r.runs, argv)
			r.envs = append(r.envs, env)
			r.ran = true

			if raw, rerr := os.ReadFile(r.creds); rerr == nil {
				r.sawCreds = string(raw)

				if st, serr := os.Stat(r.creds); serr == nil {
					r.sawMode = st.Mode().Perm()
				}
			}

			// The helper makes its files readable by everybody.
			_ = os.Chmod(r.private, 0o755)

			return []byte(r.output), r.runErr
		},
		Mounts: func() ([]boxinit.Mount, error) {
			if r.ran {
				return r.table, nil
			}

			return r.before, nil
		},
		Unmount:     func(target string) error { r.unmounts = append(r.unmounts, target); return nil },
		KillProxies: func() { r.kills++ },
		Started:     func() { r.started++ },
		Logf:        func(format string, _ ...any) { r.logs = append(r.logs, format) },
	}

	return r
}

func workspaceA() *initwire.Workspace {
	return &initwire.Workspace{
		Type: "efs", FileSystem: fsA, AccessPoint: apA, Region: "us-west-2",
		Credentials: &initwire.Credentials{AccessKeyID: "ASIAEXAMPLEEXAMPLE00", SecretAccessKey: secret, SessionToken: token},
	}
}

func codeOf(err error) string {
	var e *initwire.Error
	if errors.As(err, &e) {
		return e.Code
	}

	return ""
}

// TestHelperCommandIsFixed: one command, the fixed target, fixed options, a
// fixed environment; the request contributes three identifiers and nothing
// else, and the credentials are in a file only root can read.
func TestHelperCommandIsFixed(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	err := r.efs.Mount(context.Background(), workspaceA())
	if err != nil {
		t.Fatalf("mount: %v", err)
	}

	wantArgv := []string{
		"/sbin/mount.efs", fsA + ":/", r.target,
		"-o", "tls,iam,nosuid,nodev,awsprofile=boxd-workspace,accesspoint=" + apA + ",region=us-west-2",
	}

	if len(r.runs) != 1 || !slices.Equal(r.runs[0], wantArgv) {
		t.Fatalf("helper runs:\n got %q\nwant %q", r.runs, wantArgv)
	}

	if want := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "LANG=C"}; !slices.Equal(r.envs[0], want) {
		t.Fatalf("helper environment %q, want %q", r.envs[0], want)
	}

	for _, v := range append(slices.Clone(r.runs[0]), r.envs[0]...) {
		if strings.Contains(v, secret) || strings.Contains(v, token) || strings.Contains(v, "ASIAEXAMPLE") {
			t.Fatalf("a credential on the command line or in the environment: %q", v)
		}
	}

	wantFile := "[boxd-workspace]\naws_access_key_id=ASIAEXAMPLEEXAMPLE00\naws_secret_access_key=" + secret +
		"\naws_session_token=" + token + "\n"
	if r.sawCreds != wantFile || r.sawMode != 0o600 {
		t.Fatalf("credentials file: mode %o, content %q", r.sawMode, r.sawCreds)
	}

	for _, dir := range []string{r.private, filepath.Dir(r.creds)} {
		st, serr := os.Stat(dir)
		if serr != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v, mode %v; want 0700 after the mount", dir, serr, st.Mode().Perm())
		}
	}

	if r.started != 1 || len(r.unmounts) != 0 || r.kills != 0 {
		t.Fatalf("started=%d unmounts=%v kills=%d", r.started, r.unmounts, r.kills)
	}
}

// TestFailedMountLeavesNothing: whatever the reason, nothing stays mounted,
// no proxy runs, no credentials stay, and the caller gets a code.
func TestFailedMountLeavesNothing(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		change func(*rig)
		code   string
		ran    bool
	}{
		{"access denied", func(r *rig) {
			r.output, r.runErr, r.table = "mount.nfs4: access denied by server while mounting 127.0.0.1:/", &boxinit.ExitError{}, nil
		}, initwire.CodeAccessDenied, true},
		{"helper fails", func(r *rig) {
			r.output, r.runErr, r.table = "Failed to resolve", &boxinit.ExitError{}, nil
		}, initwire.CodeMountFailed, true},
		{"helper fails and leaves a mount", func(r *rig) {
			r.runErr = &boxinit.ExitError{}
		}, initwire.CodeMountFailed, true},
		{"helper succeeds without a mount", func(r *rig) { r.table = nil }, initwire.CodeMountFailed, true},
		{"another file system type", func(r *rig) { r.table[0].FSType = "tmpfs" }, initwire.CodeMountFailed, true},
		{"not through the local proxy", func(r *rig) { r.table[0].Source = "10.0.0.5:/" }, initwire.CodeMountFailed, true},
		{"mounted without nosuid", func(r *rig) { r.table[0].Options = "rw,nodev" }, initwire.CodeMountFailed, true},
		{"mounted without nodev", func(r *rig) { r.table[0].Options = "rw,nosuid" }, initwire.CodeMountFailed, true},
		{"two mounts at the target", func(r *rig) { r.table = append(r.table, r.table[0]) }, initwire.CodeMountFailed, true},
		{"target is a mount point already", func(r *rig) {
			r.before = []boxinit.Mount{{Point: r.target, FSType: "tmpfs"}}
		}, initwire.CodeMountFailed, false},
		{"target is a symbolic link", func(r *rig) {
			_ = os.Remove(r.target)
			_ = os.Symlink("/etc", r.target)
		}, initwire.CodeMountFailed, false},
		{"target is missing", func(r *rig) { _ = os.Remove(r.target) }, initwire.CodeMountFailed, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			r := newRig(t)
			c.change(r)

			err := r.efs.Mount(context.Background(), workspaceA())
			if codeOf(err) != c.code {
				t.Fatalf("got %v, want %s", err, c.code)
			}

			if r.ran != c.ran {
				t.Fatalf("helper ran: %v, want %v", r.ran, c.ran)
			}

			if _, serr := os.Stat(r.creds); serr == nil {
				t.Fatal("the credentials file is still there")
			}

			if r.started != 0 {
				t.Fatal("the watchdog was started for a failed mount")
			}

			if c.ran && r.kills != 1 {
				t.Fatalf("proxies killed %d times, want once", r.kills)
			}

			if c.ran && len(r.table) > 0 && !slices.Equal(r.unmounts, slices.Repeat([]string{r.target}, len(r.table))) {
				t.Fatalf("unmounts %q for the table %v", r.unmounts, r.table)
			}

			if e := initwire.AsError(err); strings.Contains(e.Message, secret) || strings.Contains(e.Message, r.output) && r.output != "" {
				t.Fatalf("the message carries the helper's text or a secret: %q", e.Message)
			}
		})
	}
}

func TestRefreshReplacesTheFile(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	err := r.efs.Mount(context.Background(), workspaceA())
	if err != nil {
		t.Fatal(err)
	}

	// What the helper keeps for the mount: the watchdog signs a new
	// certificate when this one is gone.
	state := filepath.Join(r.private, "fs-0123456789abcdef0.workspace.20001+")
	cert := filepath.Join(state, "certificate.pem")

	if err = os.MkdirAll(state, 0o700); err == nil {
		err = os.WriteFile(cert, []byte("old"), 0o600)
	}

	if err != nil {
		t.Fatal(err)
	}

	next := workspaceA()
	next.Credentials.SecretAccessKey = "NEWnewNEWnewNEWnewNEWnewNEWnewNEWnewNEWn"

	err = r.efs.Refresh(context.Background(), next)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(r.creds)
	if err != nil || !strings.Contains(string(raw), next.Credentials.SecretAccessKey) || strings.Contains(string(raw), secret) {
		t.Fatalf("after the refresh: %v %q", err, raw)
	}

	if st, _ := os.Stat(r.creds); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", st.Mode().Perm())
	}

	if len(r.runs) != 1 {
		t.Fatalf("a refresh ran the helper: %q", r.runs)
	}

	if _, serr := os.Stat(cert); serr == nil {
		t.Fatal("the old certificate stays: the watchdog would not sign a new one before the hour is over")
	}
}

func TestParseMounts(t *testing.T) {
	t.Parallel()

	const table = `22 1 0:21 / / rw,relatime - overlay overlay rw,lowerdir=/a
61 22 0:47 / /workspace rw,nosuid,nodev,relatime shared:1 master:2 - nfs4 127.0.0.1:/ rw,vers=4.1,port=20158
62 22 0:48 / /with\040space rw - tmpfs tmpfs rw
garbage line
`

	got := boxinit.ParseMounts(strings.NewReader(table))
	want := []boxinit.Mount{
		{Point: "/", FSType: "overlay", Source: "overlay", Options: "rw,relatime"},
		{Point: "/workspace", FSType: "nfs4", Source: "127.0.0.1:/", Options: "rw,nosuid,nodev,relatime"},
		{Point: "/with space", FSType: "tmpfs", Source: "tmpfs", Options: "rw"},
	}

	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}
