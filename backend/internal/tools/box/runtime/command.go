package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// This file is the "command" daemon mode: everything goes through
// InvokeAgentRuntimeCommand.
//
// How the command string is split into words is not documented, so scripts
// are sent base64 encoded inside a command that contains no quoting a
// tokenizer could read differently from a shell.
//
// Measured on 2026-12-16 (us-west-2, platform version V2), and what this file
// does about it:
//
//   - The command string is run by a shell, and each command is a new process
//     in the same session; nothing but /bin/bash and coreutils is needed.
//   - Output is delivered one event per line (a line longer than 64 KiB in
//     pieces of 64 KiB). When a command prints fast, some lines arrive out of
//     order: about 90 of 200,000 lines of a command that printed 1.3 MB at
//     once. Pieces of one line were never seen out of order. A file is
//     therefore read as a single line, followed by its checksum.
//   - Output still in the pipe when the command's process exits is lost (up
//     to 64 KiB, the pipe's buffer). Scripts whose output matters end with a
//     short pause, see drain.
//   - A command that runs for 150 s keeps its session, also when the
//     runtime's idle timeout is 60 s and the container reports Healthy.
//
// pass_identity has no effect in this mode: the command interface carries no
// custom request header (architecture §12 item 3), so the box holds no token.

const (
	// maxCommandLength is the limit of the command field
	// (reference/sources/aws-agentcore-api/API_InvokeAgentRuntimeCommand.md).
	maxCommandLength = 65536
	// writeChunk is how many bytes of a file one write command carries: the
	// content is base64 encoded once for the shell and once more with the
	// script, and several chunks are batched up to maxScript.
	writeChunk = 24000
	maxScript  = 44000
	// Exit codes of agentbox's own scripts.
	exitGone     = 125
	exitNotFound = 44
	// drain keeps the script's process alive for a moment after its last
	// output: AgentCore stops reading a command's output when its process
	// exits, and drops what is still in the pipe.
	drain = "sleep 0.2 2>/dev/null || sleep 1\n"
)

// marker is the file Start leaves in a session. A script that does not find
// it runs in a session AWS created anew under the same id, after the box's
// session had ended: the box is gone, and running there would silently hand
// the caller an empty box.
func marker(t target) string {
	return "/tmp/.agentbox-" + t.sessionID
}

// shq quotes s as one shell word.
func shq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// resolve makes a caller's path absolute against the working directory.
func resolve(workdir, p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) {
		return "", core.Invalid("path is required and must not contain a NUL byte")
	}

	if !path.IsAbs(p) {
		p = path.Join(workdir, p)
	}

	return path.Clean(p), nil
}

// result is how a script ended.
type result struct {
	exit     int
	timedOut bool
}

// script runs body with bash in the session. With guard it first checks the
// session marker and answers box.ErrSessionGone when it is missing.
func (b *Backend) script(
	ctx context.Context, s box.Session, t target, body string, guard bool, timeout time.Duration,
	output func(stdout, stderr string),
) (result, error) {
	nonce := core.NewID()

	var full strings.Builder

	if guard {
		fmt.Fprintf(&full, "[ -e %s ] || { echo %s >&2; exit %d; }\n", shq(marker(t)), nonce, exitGone)
	}

	full.WriteString(body)

	encoded := base64.StdEncoding.EncodeToString([]byte(full.String()))

	command := `/bin/bash -c "echo ` + encoded + ` | base64 -d | /bin/bash"`
	if len(command) > maxCommandLength {
		return result{}, core.Invalid("the command is too long for this environment")
	}

	ac, err := b.agentCore(ctx, s, b)
	if err != nil {
		return result{}, err
	}

	// The marker's sentinel is the first thing on stderr; it is held back
	// from the caller until it is known not to be one.
	var held strings.Builder

	sentinel := nonce + "\n"
	holding := guard

	exit, timedOut, err := ac.command(ctx, t, command, timeout, func(stdout, stderr string) {
		if holding && stderr != "" {
			held.WriteString(stderr)

			if strings.HasPrefix(sentinel, held.String()) {
				stderr = ""
			} else {
				stderr, holding = held.String(), false
			}
		}

		if output != nil && (stdout != "" || stderr != "") {
			output(stdout, stderr)
		}
	})
	if err != nil {
		return result{}, awsErr(err, "run a command")
	}

	if guard && exit == exitGone && held.String() == sentinel {
		return result{}, fmt.Errorf("runtime: the session marker is missing: %w", box.ErrSessionGone)
	}

	if holding && held.Len() > 0 && output != nil {
		output("", held.String())
	}

	return result{exit: exit, timedOut: timedOut}, nil
}

// capture runs a guarded script and returns its output, bounded.
func (b *Backend) capture(
	ctx context.Context, s box.Session, body string, limit int,
) (stdout, stderr string, res result, err error) {
	t, err := targetOf(s)
	if err != nil {
		return "", "", result{}, err
	}

	var (
		out, errOut bytes.Buffer
		tooLarge    bool
	)

	res, err = b.script(ctx, s, t, body, true, defaultCommandTimeout, func(so, se string) {
		if out.Len()+len(so) > limit {
			tooLarge = true

			return
		}

		out.WriteString(so)

		if errOut.Len() < 4096 {
			errOut.WriteString(se)
		}
	})
	if err != nil {
		return "", "", result{}, err
	}

	if tooLarge {
		return "", "", result{}, core.Invalid("the output is too large for this environment")
	}

	return out.String(), errOut.String(), res, nil
}

// startCommand creates the session by running its first command: the
// working directory and the session marker. Both are repeatable.
func (b *Backend) startCommand(ctx context.Context, s box.Session, t target) error {
	body := fmt.Sprintf("mkdir -p -- %s && : > %s\n", shq(workdirOf(s.Env)), shq(marker(t)))

	res, err := b.script(ctx, s, t, body, false, 60*time.Second, nil)
	if err != nil {
		return err
	}

	if res.exit != 0 || res.timedOut {
		// The session exists but is not a usable box. End it, so that this
		// is a creation that created nothing.
		_ = b.Stop(ctx, s)

		return core.Internal(fmt.Errorf("runtime: session initialisation exited with %d", res.exit))
	}

	return nil
}

// execCommand runs the caller's command in its own bash, in the working
// directory.
func (b *Backend) execCommand(
	ctx context.Context, s box.Session, t target, command string, timeout time.Duration, emit func(box.Event),
) error {
	// The command gets no standard input: the script itself arrives on it.
	body := fmt.Sprintf("cd -- %s 2>/dev/null || cd /\n/bin/bash -c %s </dev/null\nagentbox_rc=$?\n%sexit $agentbox_rc\n",
		shq(workdirOf(s.Env)), shq(command), drain)

	begin := b.now()

	res, err := b.script(ctx, s, t, body, true, timeout, func(stdout, stderr string) {
		if stdout != "" {
			emit(box.Event{Stdout: stdout})
		}

		if stderr != "" {
			emit(box.Event{Stderr: stderr})
		}
	})
	if err != nil {
		return err
	}

	exit := &box.Exit{Code: res.exit, Duration: b.now().Sub(begin)}
	if res.timedOut {
		exit.Error = "timed out"
	}

	emit(box.Event{Exit: exit})

	return nil
}

// writeFilesCommand writes files with base64 through the shell, a chunk at a
// time, batching small files into one command.
func (b *Backend) writeFilesCommand(ctx context.Context, s box.Session, files []box.File) error {
	workdir := workdirOf(s.Env)

	var (
		batch strings.Builder
		steps []string
	)

	for _, f := range files {
		p, err := resolve(workdir, f.Path)
		if err != nil {
			return err
		}

		data := fileBytes(f)
		q := shq(p)

		steps = append(steps, fmt.Sprintf("mkdir -p -- %s && : > %s", shq(path.Dir(p)), q))

		for len(data) > 0 {
			n := min(len(data), writeChunk)
			steps = append(steps, fmt.Sprintf("printf %%s %s | base64 -d >> %s",
				base64.StdEncoding.EncodeToString(data[:n]), q))
			data = data[n:]
		}
	}

	flush := func() error {
		if batch.Len() == 0 {
			return nil
		}

		_, stderr, res, err := b.capture(ctx, s, "set -e\n"+batch.String(), 4096)

		batch.Reset()

		if err != nil {
			return err
		}

		if res.exit != 0 {
			return core.Invalid("cannot write the file: %s", firstLine(stderr))
		}

		return nil
	}

	for _, step := range steps {
		if batch.Len()+len(step) > maxScript {
			err := flush()
			if err != nil {
				return err
			}
		}

		batch.WriteString(step)
		batch.WriteByte('\n')
	}

	return flush()
}

func (b *Backend) readFileCommand(ctx context.Context, s box.Session, p string) ([]byte, error) {
	abs, err := resolve(workdirOf(s.Env), p)
	if err != nil {
		return nil, err
	}

	// One line of base64, then the checksum and the size of the file: lines
	// may arrive out of order, and the end of the output may be lost.
	q := shq(abs)
	body := fmt.Sprintf("[ -f %[1]s ] || exit %[2]d\nbase64 < %[1]s | tr -d '\\n'\nprintf '\\n%%s\\n' \"$(cksum < %[1]s)\"\n%[3]s",
		q, exitNotFound, drain)

	stdout, stderr, res, err := b.capture(ctx, s, body, base64.StdEncoding.EncodedLen(maxFileSize)+256)
	if err != nil {
		return nil, err
	}

	switch {
	case res.exit == exitNotFound:
		return nil, core.NotFound("file")
	case res.exit != 0:
		return nil, core.Invalid("cannot read the file: %s", firstLine(stderr))
	}

	incomplete := func(cause error) error {
		return core.Unavailable("the file content arrived incomplete", time.Second, cause)
	}

	encoded, trailer, _ := strings.Cut(stdout, "\n")

	data, derr := base64.StdEncoding.DecodeString(encoded)
	if derr != nil {
		return nil, incomplete(derr)
	}

	var (
		sum  uint32
		size int
	)

	if n, _ := fmt.Sscanf(trailer, "%d %d", &sum, &size); n != 2 || size != len(data) || sum != cksum(data) {
		return nil, incomplete(errors.New("runtime: the file's checksum does not match what arrived"))
	}

	return data, nil
}

// cksum is the POSIX cksum of data: CRC-32 with the polynomial 0x04C11DB7,
// most significant bit first, over the data followed by its length.
func cksum(data []byte) uint32 {
	var crc uint32

	step := func(c byte) {
		crc ^= uint32(c) << 24

		for range 8 {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}

	for _, c := range data {
		step(c)
	}

	for n := len(data); n > 0; n >>= 8 {
		step(byte(n))
	}

	return ^crc
}

func (b *Backend) listFilesCommand(ctx context.Context, s box.Session, p string) ([]box.FileInfo, error) {
	if p == "" {
		p = "."
	}

	dir, err := resolve(workdirOf(s.Env), p)
	if err != nil {
		return nil, err
	}

	// One line per entry: type, size, name. POSIX shell only; no GNU find.
	body := fmt.Sprintf(`[ -d %[1]s ] || exit %[2]d
cd -- %[1]s || exit %[2]d
for f in * .[!.]* ..?*; do
  [ -e "$f" ] || [ -L "$f" ] || continue
  if [ -d "$f" ] && [ ! -L "$f" ]; then printf 'd\t0\t%%s\n' "$f"
  else printf 'f\t%%s\t%%s\n' "$(wc -c < "$f" 2>/dev/null || echo 0)" "$f"; fi
done
%[3]s`, shq(dir), exitNotFound, drain)

	stdout, stderr, res, err := b.capture(ctx, s, body, 4<<20)
	if err != nil {
		return nil, err
	}

	switch {
	case res.exit == exitNotFound:
		return nil, core.NotFound("directory")
	case res.exit != 0:
		return nil, core.Invalid("cannot list the directory: %s", firstLine(stderr))
	}

	var out []box.FileInfo

	for line := range strings.SplitSeq(stdout, "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 || parts[2] == "" {
			continue // an empty line, or a name with a line break
		}

		size, _ := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)

		out = append(out, box.FileInfo{
			Path:      path.Join(dir, parts[2]),
			Directory: parts[0] == "d",
			Size:      size,
		})
	}

	return out, nil
}

func (b *Backend) removeFilesCommand(ctx context.Context, s box.Session, paths []string) error {
	if len(paths) == 0 {
		return nil
	}

	workdir := workdirOf(s.Env)

	var body strings.Builder

	body.WriteString("rm -rf --")

	for _, p := range paths {
		abs, err := resolve(workdir, p)
		if err != nil {
			return err
		}

		if abs == "/" || abs == path.Clean(workdir) {
			return core.Invalid("the working directory cannot be removed")
		}

		body.WriteString(" " + shq(abs))
	}

	body.WriteByte('\n')

	_, stderr, res, err := b.capture(ctx, s, body.String(), 4096)
	if err != nil {
		return err
	}

	if res.exit != 0 {
		return core.Invalid("cannot remove: %s", firstLine(stderr))
	}

	return nil
}

// firstLine is the first line of a script's error output, shortened. It is
// output of the caller's own box.
func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 200 {
		s = s[:200]
	}

	if s == "" {
		return "the command failed"
	}

	return s
}
