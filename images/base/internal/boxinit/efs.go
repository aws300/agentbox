package boxinit

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws300/agentbox/images/base/internal/initwire"
)

// What the EFS mount is made of. None of it comes from a request.
const (
	// efsHelper is the mount helper of amazon-efs-utils. It is run
	// directly, not through mount(8).
	efsHelper = "/sbin/mount.efs"
	// efsProfile is the profile of the credentials file the helper reads.
	efsProfile = "boxd-workspace"
	// efsCredentials is where the helper (and its watchdog) look for that
	// profile: root's own file, whatever HOME says.
	efsCredentials = "/root/.aws/credentials"
	// efsOptions are the mount options, followed by the access point and
	// the region. tls and iam send the mount through EFS Endpoints (the
	// image sets connection_mode = endpoint); nosuid and nodev keep a file
	// of the workspace from giving anybody anything.
	efsOptions = "tls,iam,nosuid,nodev,awsprofile=" + efsProfile
	// helperPath is the PATH of the helper: system directories only.
	helperPath = "/usr/sbin:/usr/bin:/sbin:/bin"
)

// efsPrivate are the directories in which the helper keeps its state and
// logs. The helper makes its files there readable by everybody, and the
// certificate request among them holds the access key id, the session token
// and a signature (not the secret key). boxd-init owns the directories and
// closes them to everybody else before the helper first runs.
var efsPrivate = []string{"/run/efs", "/var/log/amazon/efs", "/root/.aws"}

// Mount is one line of /proc/self/mountinfo.
type Mount struct {
	Point, FSType, Source, Options string
}

// EFS mounts an access point with amazon-efs-utils.
type EFS struct {
	// Run runs a command (Procs.Run).
	Run func(ctx context.Context, argv, env []string) ([]byte, error)
	// Started is called after a mount succeeded.
	Started func()
	Logf    func(format string, args ...any)

	// The rest is replaced in tests only.
	Target      string
	Credentials string
	// Certificates is the pattern of the client certificates the helper
	// keeps, one per mount.
	Certificates string
	Private      []string
	Mounts       func() ([]Mount, error)
	Unmount      func(target string) error
	KillProxies  func()
}

func (e *EFS) defaults() {
	if e.Target == "" {
		e.Target = Target
	}

	if e.Credentials == "" {
		e.Credentials = efsCredentials
	}

	if e.Private == nil {
		e.Private = efsPrivate
	}

	if e.Certificates == "" {
		e.Certificates = "/run/efs/*+/certificate.pem"
	}

	if e.Mounts == nil {
		e.Mounts = ReadMounts
	}

	if e.Unmount == nil {
		e.Unmount = func(target string) error { return syscall.Unmount(target, syscall.MNT_DETACH) }
	}

	if e.KillProxies == nil {
		e.KillProxies = killProxies
	}

	if e.Logf == nil {
		e.Logf = func(string, ...any) {}
	}
}

// helperArgs is the command line of the one mount.
func helperArgs(w *initwire.Workspace, target string) []string {
	return []string{
		efsHelper, w.FileSystem + ":/", target,
		"-o", efsOptions + ",accesspoint=" + w.AccessPoint + ",region=" + w.Region,
	}
}

func helperEnv() []string {
	return []string{"PATH=" + helperPath, "HOME=/root", "LANG=C"}
}

// Mount mounts w at the target, or leaves nothing mounted.
func (e *EFS) Mount(ctx context.Context, w *initwire.Workspace) error {
	e.defaults()

	err := e.prepare()
	if err != nil {
		e.Logf("boxd-init: mount: %v", err)

		return initwire.Errorf(initwire.CodeMountFailed, "the box cannot mount: %s", reason(err))
	}

	err = writeCredentials(e.Credentials, w.Credentials)
	if err != nil {
		e.Logf("boxd-init: mount: %v", err)

		return initwire.Errorf(initwire.CodeMountFailed, "the box cannot keep the credentials")
	}

	out, err := e.Run(ctx, helperArgs(w, e.Target), helperEnv())
	if err == nil {
		err = e.verify()
	}

	e.closePrivate()

	if err != nil {
		e.Logf("boxd-init: mount failed: %v: %s", err, scrub(tail(out, 600), w.Credentials))
		e.undo()

		return classify(ctx, out)
	}

	if e.Started != nil {
		e.Started()
	}

	return nil
}

// prepare checks the target and closes the helper's directories.
func (e *EFS) prepare() error {
	st, err := os.Lstat(e.Target)
	if err != nil {
		return fmt.Errorf("target: %w", err)
	}

	if !st.IsDir() {
		return errors.New("target is not a directory")
	}

	mounts, err := e.Mounts()
	if err != nil {
		return fmt.Errorf("mount table: %w", err)
	}

	for _, m := range mounts {
		if m.Point == e.Target {
			return errors.New("target is a mount point already")
		}
	}

	for _, dir := range e.Private {
		err = os.MkdirAll(dir, 0o700)
		if err != nil {
			return fmt.Errorf("private directory: %w", err)
		}
	}

	e.closePrivate()

	return nil
}

func (e *EFS) closePrivate() {
	for _, dir := range e.Private {
		_ = os.Chmod(dir, 0o700)
	}
}

// verify checks that the target is now exactly one NFS mount through the
// local TLS proxy, with the options that were asked for.
func (e *EFS) verify() error {
	mounts, err := e.Mounts()
	if err != nil {
		return fmt.Errorf("mount table: %w", err)
	}

	var at []Mount

	for _, m := range mounts {
		if m.Point == e.Target {
			at = append(at, m)
		}
	}

	if len(at) != 1 {
		return fmt.Errorf("%d mounts at the target", len(at))
	}

	m := at[0]
	opts := "," + m.Options + ","

	if m.FSType != "nfs4" || !strings.HasPrefix(m.Source, "127.0.0.1:") ||
		!strings.Contains(opts, ",nosuid,") || !strings.Contains(opts, ",nodev,") {
		return fmt.Errorf("unexpected mount at the target: %s %s", m.FSType, m.Options)
	}

	return nil
}

// undo removes what a failed mount left: a mount at the target, the proxy,
// the credentials.
func (e *EFS) undo() {
	mounts, err := e.Mounts()
	if err == nil {
		for _, m := range mounts {
			if m.Point == e.Target {
				_ = e.Unmount(e.Target)
			}
		}
	}

	e.KillProxies()

	_ = os.Remove(e.Credentials)
}

// classify turns a failed mount into a code. The text of the helper is not
// passed on.
func classify(ctx context.Context, out []byte) error {
	switch {
	// Before the timeout: a helper that was refused may still be trying
	// again when its time is up.
	case bytes.Contains(out, []byte("access denied")), bytes.Contains(out, []byte("AccessDenied")):
		return initwire.Errorf(initwire.CodeAccessDenied, "the file system refused the credentials for this access point")
	case ctx.Err() != nil:
		return initwire.Errorf(initwire.CodeTimeout, "the mount did not finish in time")
	default:
		return initwire.Errorf(initwire.CodeMountFailed, "the mount helper failed")
	}
}

// Refresh replaces the credentials file and has the helper's watchdog sign
// a new client certificate with it at once: the watchdog signs one whenever
// the certificate of a mount is missing (it looks every second), and
// otherwise only once an hour. The certificate is what the TLS proxy
// authenticates with each time it connects; the mount itself is untouched.
func (e *EFS) Refresh(_ context.Context, w *initwire.Workspace) error {
	e.defaults()

	err := writeCredentials(e.Credentials, w.Credentials)
	if err != nil {
		e.Logf("boxd-init: refresh: %v", err)

		return initwire.Errorf(initwire.CodeMountFailed, "the box cannot keep the credentials")
	}

	certificates, _ := filepath.Glob(e.Certificates)
	for _, c := range certificates {
		_ = os.Remove(c)
	}

	return nil
}

// warmupTarget is where the warmup's mount attempt points. It never
// succeeds: the identifiers and the credentials are made up.
const warmupTarget = "/run/boxd-init/warmup"

// Warmup runs what a mount runs, so that the files it reads are fast in a
// new session (boxd's /warmup): the helper, its interpreter and modules,
// openssl, the TLS proxy and mount.nfs4. The attempt is cut off after a few
// seconds and everything it made is removed.
func (e *EFS) Warmup(ctx context.Context) {
	e.defaults()

	begin := time.Now()

	for _, argv := range [][]string{
		{efsHelper, "--version"}, {"/usr/bin/efs-proxy", "--help"},
		{"/usr/bin/openssl", "version"}, {"/sbin/mount.nfs4", "-V"},
	} {
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, _ = e.Run(c, argv, helperEnv())

		cancel()
	}

	for _, dir := range append([]string{warmupTarget}, e.Private...) {
		_ = os.MkdirAll(dir, 0o700)
	}

	e.closePrivate()

	// The box's own region, so that the attempt goes as far as a real one.
	region := os.Getenv("AWS_REGION")
	if (&initwire.Workspace{Region: region}).RegionOK() != nil {
		region = "us-east-1"
	}

	fake := &initwire.Workspace{
		FileSystem: "fs-00000000000000000", AccessPoint: "fsap-00000000000000000", Region: region,
		Credentials: &initwire.Credentials{
			AccessKeyID: "ASIA0000000000000000", SecretAccessKey: strings.Repeat("0", 40), SessionToken: strings.Repeat("0", 64),
		},
	}

	if writeCredentials(e.Credentials, fake.Credentials) == nil {
		c, cancel := context.WithTimeout(ctx, 6*time.Second)
		_, _ = e.Run(c, helperArgs(fake, warmupTarget), helperEnv())

		cancel()
	}

	_ = e.Unmount(warmupTarget)
	e.KillProxies()

	_ = os.Remove(e.Credentials)

	if stale, err := filepath.Glob("/run/efs/*fs-00000000000000000*"); err == nil {
		for _, p := range stale {
			_ = os.RemoveAll(p)
		}
	}

	e.Logf("boxd-init: warmup of the mount helper finished in %s", time.Since(begin).Round(time.Millisecond))
}

// writeCredentials writes the profile, readable by root alone, replacing
// the file in one step.
func writeCredentials(path string, c *initwire.Credentials) error {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return fmt.Errorf("credentials: %w", err)
	}

	tmp := path + ".new"

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("credentials: %w", err)
	}

	_, err = fmt.Fprintf(f, "[%s]\naws_access_key_id=%s\naws_secret_access_key=%s\naws_session_token=%s\n",
		efsProfile, c.AccessKeyID, c.SecretAccessKey, c.SessionToken)
	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}

	if err == nil {
		err = os.Rename(tmp, path)
	}

	if err != nil {
		_ = os.Remove(tmp)

		return fmt.Errorf("credentials: %w", err)
	}

	return nil
}

// ReadMounts reads the mount table of this process.
func ReadMounts() ([]Mount, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("mount table: %w", err)
	}

	defer func() { _ = f.Close() }()

	return ParseMounts(f), nil
}

// ParseMounts reads mountinfo lines:
// "id parent major:minor root point options [optional...] - fstype source superoptions".
func ParseMounts(r io.Reader) []Mount {
	var out []Mount

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)

	for sc.Scan() {
		left, right, ok := strings.Cut(sc.Text(), " - ")
		if !ok {
			continue
		}

		l, r := strings.Fields(left), strings.Fields(right)
		if len(l) < 6 || len(r) < 2 {
			continue
		}

		out = append(out, Mount{Point: unescape(l[4]), Options: l[5], FSType: r[0], Source: r[1]})
	}

	return out
}

// unescape undoes the octal escapes of mountinfo ("\040" is a space).
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}

	var b strings.Builder

	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))

				i += 3

				continue
			}
		}

		b.WriteByte(s[i])
	}

	return b.String()
}

// killProxies ends every TLS proxy of the helper. A box has at most one
// mount, so every one of them is its own.
func killProxies() {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}

	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 {
			continue
		}

		comm, err := os.ReadFile("/proc/" + entry.Name() + "/comm")
		if err != nil {
			continue
		}

		name := strings.TrimSpace(string(comm))
		if name == "efs-proxy" || name == "mount.nfs4" {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func tail(b []byte, n int) []byte {
	if len(b) > n {
		return b[len(b)-n:]
	}

	return b
}

// scrub removes the values of the credentials from a text that is logged.
// The helper does not print them; this is for the day it does.
func scrub(text []byte, c *initwire.Credentials) string {
	s := string(text)

	if c != nil {
		for _, v := range []string{c.SecretAccessKey, c.SessionToken, c.AccessKeyID} {
			if v != "" {
				s = strings.ReplaceAll(s, v, "<removed>")
			}
		}
	}

	return strings.Join(strings.Fields(s), " ")
}

// reason is a short text for an error of prepare; it has no value of a
// request in it.
func reason(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Op + " failed"
	}

	return err.Error()
}
