package boxd

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/aws300/agentbox/images/base/internal/initwire"
)

// The end of a box with a mounted workspace. StopRuntimeSession reaches a
// box as SIGTERM and the box is gone a few seconds later, which is not
// enough to write out what programs wrote without fsync (measured
// 2026-12-18: 88 to 310 MiB lost by a writer at full speed). agentbox
// therefore asks for the write-out first and stops the session after the
// answer:
//
//	POST /invocations
//	{"action":"workspace-flush","session":"<id>",
//	 "workspace":{"refreshKey":"<the key of the initialisation>"},
//	 "timeoutSeconds":120}
//
//	{"status":"flushed","daemon":"boxd","version":"…","seconds":3.2}
//	{"status":"error","daemon":"boxd","version":"…","code":"workspace_flush_timeout","message":"…"}
//
// The status is always 200 (see handleInvocations). The request is checked
// like "workspace-refresh": it must name the session of the box and carry
// its refresh key; boxd-init compares them, boxd does not look. A request
// that fails the check changes nothing.
//
// Once it passes, the box has ended: every request of the box protocol is
// answered 410 with ErrorFlushed, boxd lets go of the workspace, and
// boxd-init stops the processes of the box user (SIGTERM, a grace, SIGKILL),
// writes the workspace out and unmounts it (boxinit.Flush). "seconds" is how
// long that took. The request may be repeated: after a flush that was done
// it answers "flushed" with "seconds" 0; after one that ran out of time
// (workspace_flush_timeout) the write-out goes on, and a repeated request
// waits for it. boxd keeps running until the session is stopped.
//
// timeoutSeconds is 1 to 300; without it 120.

// actionFlush is the action of /invocations that ends a box and writes its
// mounted workspace out.
const actionFlush = "workspace-flush"

// flushWaitMax is the longest boxd waits for boxd-init: the longest flush
// and a margin for the answer.
const flushWaitMax = (initwire.MaxFlushSeconds + 20) * time.Second

func (d *Daemon) handleFlush(w http.ResponseWriter, r *http.Request, session string, ws, timeout json.RawMessage) {
	// A caller that goes away does not stop the write-out.
	seconds, ferr := d.flush(context.WithoutCancel(r.Context()), session, ws, timeout)
	if ferr != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "error", "daemon": "boxd", "version": Version, "code": ferr.Code, "message": ferr.Message,
		})

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "flushed", "daemon": "boxd", "version": Version, "seconds": seconds,
	})
}

func (d *Daemon) flush(ctx context.Context, session string, ws, timeout json.RawMessage) (float64, *initwire.Error) {
	if d.init == nil {
		return 0, initwire.Errorf(initwire.CodeUnsupported, "this box was started without boxd-init")
	}

	if len(ws) == 0 || string(ws) == "null" {
		return 0, initwire.Errorf(initwire.CodeInvalid, "flush without a refresh key")
	}

	limit := initwire.DefaultFlushSeconds

	if len(timeout) > 0 && string(timeout) != "null" {
		n, err := strconv.Atoi(string(timeout))
		if err != nil || n < 1 || n > initwire.MaxFlushSeconds {
			return 0, initwire.Errorf(initwire.CodeInvalid, "timeout")
		}

		limit = n
	}

	d.initMu.Lock()
	defer d.initMu.Unlock()

	// First the check alone: a request without the key must stop nothing.
	_, ferr := d.flushOp(ctx, initwire.OpFlushBegin, session, ws, 0)
	if ferr != nil {
		return 0, ferr
	}

	d.end()

	reply, ferr := d.flushOp(ctx, initwire.OpFlush, session, ws, limit)
	if ferr != nil {
		return 0, ferr
	}

	d.logf("flush: workspace written out and unmounted in %d ms", reply.FlushMillis)

	return float64(reply.FlushMillis) / 1000, nil
}

// flushOp sends one request of a flush to boxd-init. The workspace member is
// passed on as it came, undecoded.
func (d *Daemon) flushOp(
	ctx context.Context, op, session string, ws json.RawMessage, limit int,
) (*initwire.Reply, *initwire.Error) {
	sess, _ := json.Marshal(session)
	req := make([]byte, 0, len(ws)+len(sess)+96)
	req = append(req, `{"op":"`+op+`","session":`...)
	req = append(req, sess...)

	wait := mountWait

	if limit > 0 {
		req = append(req, `,"timeoutSeconds":`...)
		req = strconv.AppendInt(req, int64(limit), 10)
		wait = time.Duration(limit)*time.Second + 20*time.Second
	}

	req = append(req, `,"workspace":`...)
	req = append(req, ws...)
	req = append(req, '}')

	defer initwire.Wipe(req)

	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	reply, err := d.init.Do(ctx, req)
	if err != nil {
		d.logf("flush: boxd-init: %v", err)

		return nil, initwire.Errorf(initwire.CodeFlushFailed, "boxd-init did not answer")
	}

	if !reply.OK {
		return nil, &initwire.Error{Code: reply.Code, Message: reply.Message}
	}

	return reply, nil
}

// end is the box taking no more work: every request of the box protocol is
// refused from now on, and boxd lets go of the workspace so that it can be
// unmounted. The processes of the box are stopped by boxd-init, which gives
// them a signal they can handle first.
func (d *Daemon) end() {
	if d.ended.Swap(true) {
		return
	}

	// The file interfaces keep a directory they can use; it is empty and
	// nothing reaches it any more.
	empty, err := os.MkdirTemp("", "boxd-ended-*")
	if err != nil {
		return
	}

	root, err := os.OpenRoot(empty)
	if err != nil {
		return
	}

	if old := d.root.Swap(root); old != nil {
		_ = old.Close()
	}

	d.logf("flush: the box has ended; the workspace is released")
}
