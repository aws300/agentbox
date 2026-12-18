// Package boxinit is the root side of a box: what boxd-init, process 1 of the
// image, does with a request of boxd (see internal/initwire).
//
// It has one job: at the first initialisation of a session, mount the one
// EFS access point the request names at Target, with the credentials the
// request carries. Everything a request can cause is fixed here:
//
//   - one target (Target), which no request can name;
//   - one mount helper with fixed options; the request contributes a file
//     system id, an access point id and a region, each matched against a
//     strict pattern, and nothing of it reaches a shell;
//   - one decision per box: the first initialisation latches "no workspace"
//     or "this workspace, for this session". A later request cannot mount
//     where none was asked for, mount another access point, or mount for
//     another session. That is what keeps the box user out: by the time any
//     command of the box runs, the decision has been made.
//
// A mount that fails is reported with a code of initwire and leaves nothing
// mounted; it is never replaced by the local directory.
package boxinit

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws300/agentbox/images/base/internal/initwire"
)

// Target is the only path a workspace is ever mounted at.
const Target = "/workspace"

// Mounter does the privileged work. The real one is EFS (efs.go); tests use
// a fake.
type Mounter interface {
	// Mount mounts w at Target. On an error nothing is left mounted.
	Mount(ctx context.Context, w *initwire.Workspace) error
	// Refresh replaces the credentials of the mounted workspace.
	Refresh(ctx context.Context, w *initwire.Workspace) error
	// Warmup runs the mount helper's programs once without mounting
	// anything at Target.
	Warmup(ctx context.Context)
}

// Flusher ends a box that has a mounted workspace. The real one is Flush
// (flush.go); tests use a fake.
type Flusher interface {
	// Flush stops the processes of the box user, writes the workspace out
	// and unmounts it. It returns when all of that is done; it cannot be
	// interrupted, because the write-out is one system call.
	Flush() error
}

// Config configures a Supervisor.
type Config struct {
	Mounter Mounter
	// Flusher ends the box (OpFlush). Nil: a flush is answered with
	// CodeUnsupported.
	Flusher Flusher
	// FileSystem, when set, is the only file system a request may name
	// (the image's BOXD_WORKSPACE_FILE_SYSTEM).
	FileSystem string
	// Unsupported, when set, is why this start of the image cannot mount;
	// a request for a workspace is then answered with CodeUnsupported.
	Unsupported string
	// MountTimeout bounds one mount. Default 45 s.
	MountTimeout time.Duration
	Logf         func(format string, args ...any)
}

// Supervisor holds the decision of a box and serves requests one at a time.
type Supervisor struct {
	cfg Config

	mu sync.Mutex
	// latched: an initialisation was seen. session and want are what it
	// named; want is nil for a box without a workspace.
	latched bool
	session string
	want    *initwire.Workspace
	// mounted: want is mounted at Target.
	mounted bool
	// refreshKey is the SHA-256 of the key the first initialisation gave;
	// nil: the box accepts no refresh.
	refreshKey []byte
	// ending: a flush was asked for with the right key. The box takes no
	// initialisation and no refresh any more. flushed: it is written out
	// and unmounted.
	ending  bool
	flushed bool
	// attempt is the flush that is running or that ran last and failed.
	attempt *flushAttempt
}

// flushAttempt is one run of the Flusher. It outlives the request that
// started it when that request runs out of time; the next one waits for it.
type flushAttempt struct {
	done  chan struct{}
	err   error
	begin time.Time
}

// New returns a Supervisor.
func New(cfg Config) *Supervisor {
	if cfg.MountTimeout <= 0 {
		cfg.MountTimeout = 45 * time.Second
	}

	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}

	return &Supervisor{cfg: cfg}
}

// Handle answers one datagram. It never returns a value of the request.
func (s *Supervisor) Handle(ctx context.Context, raw []byte) []byte {
	reply := s.handle(ctx, raw)

	out, err := json.Marshal(reply)
	if err != nil {
		return []byte(`{"ok":false,"code":"` + initwire.CodeMountFailed + `"}`)
	}

	return out
}

func (s *Supervisor) handle(ctx context.Context, raw []byte) *initwire.Reply {
	req, err := initwire.Decode(raw)
	if err != nil {
		return fail(err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch req.Op {
	case initwire.OpWarmup:
		err = s.warmup(ctx)
	case initwire.OpRefresh:
		err = s.refresh(ctx, req)
	case initwire.OpFlushBegin:
		err = s.authorizeFlush(req)
		if err == nil {
			return &initwire.Reply{OK: true, Workspace: s.state(), Flushed: s.flushed}
		}
	case initwire.OpFlush:
		var took time.Duration

		took, err = s.flush(ctx, req)
		if err == nil {
			return &initwire.Reply{OK: true, Workspace: s.state(), Flushed: true, FlushMillis: took.Milliseconds()}
		}
	default:
		var took time.Duration

		took, err = s.init(ctx, req)
		if err == nil && took > 0 {
			return &initwire.Reply{OK: true, Workspace: s.state(), MountMillis: took.Milliseconds()}
		}
	}

	if err != nil {
		e := initwire.AsError(err)
		s.cfg.Logf("boxd-init: %s refused or failed: %s: %s", req.Op, e.Code, e.Message)

		return fail(err)
	}

	return &initwire.Reply{OK: true, Workspace: s.state()}
}

func fail(err error) *initwire.Reply {
	e := initwire.AsError(err)

	return &initwire.Reply{Code: e.Code, Message: e.Message}
}

func (s *Supervisor) state() string {
	if s.mounted {
		return initwire.StateMounted
	}

	return initwire.StateLocal
}

// warmup is only for the time before any session: afterwards the box user
// could ask for it.
func (s *Supervisor) warmup(ctx context.Context) error {
	if s.latched {
		return initwire.Errorf(initwire.CodeRefused, "the box is initialised")
	}

	if s.cfg.Unsupported == "" {
		s.cfg.Mounter.Warmup(ctx)
	}

	return nil
}

// init is the initialisation of a session. The first one latches the
// decision; a later one must repeat it exactly (agentbox retries the call)
// and may then retry a mount that failed.
func (s *Supervisor) init(ctx context.Context, req *initwire.Request) (time.Duration, error) {
	w := req.Workspace

	if s.ending {
		return 0, initwire.Errorf(initwire.CodeRefused, "the box has ended")
	}

	if w != nil {
		if s.cfg.Unsupported != "" {
			return 0, initwire.Errorf(initwire.CodeUnsupported, "%s", s.cfg.Unsupported)
		}

		if s.cfg.FileSystem != "" && w.FileSystem != s.cfg.FileSystem {
			return 0, initwire.Errorf(initwire.CodeRefused, "not the file system of this image")
		}
	}

	if !s.latched {
		s.latched = true
		s.session = req.Session

		if w != nil {
			// Only what names the mount is kept; the credentials go to the
			// mounter and nowhere else.
			s.want = &initwire.Workspace{
				Type: w.Type, FileSystem: w.FileSystem, AccessPoint: w.AccessPoint, Region: w.Region,
			}

			if w.RefreshKey != "" {
				sum := sha256.Sum256([]byte(w.RefreshKey))
				s.refreshKey = sum[:]
			}
		}

		s.cfg.Logf("boxd-init: box initialised: workspace=%v", s.want != nil)
	} else {
		switch {
		case s.want == nil && w != nil:
			return 0, initwire.Errorf(initwire.CodeRefused, "the box was initialised without a workspace")
		case s.want != nil && req.Session != s.session:
			// A mounted box serves the session it was mounted for and no
			// other, with or without a workspace in the request.
			return 0, initwire.Errorf(initwire.CodeRefused, "the workspace belongs to another session")
		case s.want != nil && w == nil:
			return 0, initwire.Errorf(initwire.CodeRefused, "the box was initialised with a workspace")
		case s.want != nil && !s.want.Same(w):
			return 0, initwire.Errorf(initwire.CodeRefused, "the box was initialised with another workspace")
		}
	}

	if s.want == nil || s.mounted {
		return 0, nil
	}

	ctx, cancel := context.WithTimeout(ctx, s.cfg.MountTimeout)
	defer cancel()

	begin := time.Now()

	err := s.cfg.Mounter.Mount(ctx, w)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 0, initwire.Errorf(initwire.CodeTimeout, "the mount did not finish in %s", s.cfg.MountTimeout)
		}

		return 0, err //nolint:wrapcheck // an *initwire.Error, or made one by the caller
	}

	s.mounted = true
	took := max(time.Since(begin), time.Millisecond)

	s.cfg.Logf("boxd-init: workspace mounted at %s in %s", Target, took.Round(time.Millisecond))

	return took, nil
}

// refresh replaces the credentials. It needs the key the first
// initialisation gave: the box user can reach boxd's contract port from
// inside the box and does not have it.
func (s *Supervisor) refresh(ctx context.Context, req *initwire.Request) error {
	w := req.Workspace

	switch {
	case s.ending:
		return initwire.Errorf(initwire.CodeRefused, "the box has ended")
	case !s.latched || s.want == nil || !s.mounted:
		return initwire.Errorf(initwire.CodeRefused, "no workspace is mounted")
	case req.Session != s.session:
		return initwire.Errorf(initwire.CodeRefused, "the workspace belongs to another session")
	case !s.want.Same(w):
		return initwire.Errorf(initwire.CodeRefused, "the box was initialised with another workspace")
	case s.refreshKey == nil:
		return initwire.Errorf(initwire.CodeRefused, "the box accepts no refresh")
	}

	sum := sha256.Sum256([]byte(w.RefreshKey))
	if subtle.ConstantTimeCompare(sum[:], s.refreshKey) != 1 {
		return initwire.Errorf(initwire.CodeRefused, "wrong refresh key")
	}

	err := s.cfg.Mounter.Refresh(ctx, w)
	if err != nil {
		return fmt.Errorf("refresh: %w", err)
	}

	s.cfg.Logf("boxd-init: workspace credentials replaced")

	return nil
}

// authorizeFlush checks a flush as a refresh is checked (the session and the
// refresh key) and, when it passes, ends the box for every later
// initialisation and refresh.
func (s *Supervisor) authorizeFlush(req *initwire.Request) error {
	switch {
	case !s.latched || s.want == nil || (!s.mounted && !s.flushed):
		return initwire.Errorf(initwire.CodeRefused, "no workspace is mounted")
	case req.Session != s.session:
		return initwire.Errorf(initwire.CodeRefused, "the workspace belongs to another session")
	case s.refreshKey == nil:
		return initwire.Errorf(initwire.CodeRefused, "the box accepts no flush")
	}

	sum := sha256.Sum256([]byte(req.Workspace.RefreshKey))
	if subtle.ConstantTimeCompare(sum[:], s.refreshKey) != 1 {
		return initwire.Errorf(initwire.CodeRefused, "wrong refresh key")
	}

	if s.cfg.Flusher == nil {
		return initwire.Errorf(initwire.CodeUnsupported, "this box cannot write its workspace out")
	}

	if !s.ending {
		s.ending = true
		s.cfg.Logf("boxd-init: the box is ending: no initialisation and no refresh from now on")
	}

	return nil
}

// flush ends the box: see Flusher. A flush that was done answers at once. One
// that is still running, because the request that started it ran out of
// time, is waited for and not started again. One that failed is run again.
func (s *Supervisor) flush(ctx context.Context, req *initwire.Request) (time.Duration, error) {
	err := s.authorizeFlush(req)
	if err != nil {
		return 0, err
	}

	if s.flushed {
		return 0, nil
	}

	limit := time.Duration(req.TimeoutSeconds) * time.Second
	if limit <= 0 {
		limit = initwire.DefaultFlushSeconds * time.Second
	}

	a := s.attempt
	if a == nil {
		a = &flushAttempt{done: make(chan struct{}), begin: time.Now()}
		s.attempt = a

		go func() {
			a.err = s.cfg.Flusher.Flush()
			close(a.done)
		}()
	}

	wait := time.NewTimer(limit)
	defer wait.Stop()

	select {
	case <-a.done:
	case <-wait.C:
		s.cfg.Logf("boxd-init: flush: not finished in %s; it goes on", limit)

		return 0, initwire.Errorf(initwire.CodeFlushTimeout, "the workspace was not written out in %s", limit)
	case <-ctx.Done():
		return 0, initwire.Errorf(initwire.CodeFlushTimeout, "the box is going away")
	}

	s.attempt = nil

	if a.err != nil {
		s.cfg.Logf("boxd-init: flush failed: %v", a.err)

		return 0, initwire.Errorf(initwire.CodeFlushFailed, "the workspace could not be written out and unmounted")
	}

	s.flushed = true
	s.mounted = false
	took := max(time.Since(a.begin), time.Millisecond)

	s.cfg.Logf("boxd-init: workspace written out and unmounted in %s", took.Round(time.Millisecond))

	return took, nil
}

// Flushed reports whether the workspace was written out and unmounted.
func (s *Supervisor) Flushed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.flushed
}
