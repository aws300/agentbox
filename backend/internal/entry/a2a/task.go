package a2a

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/agent"
)

// A2A task states used by this server.
const (
	stateWorking   = "working"
	stateCompleted = "completed"
	stateFailed    = "failed"
	// stateCanceled is the state of a task ended by tasks/cancel.
	//
	// The spelling "canceled" and the "task not cancelable" code are not in
	// any page saved under reference/; a2a-sdk 1.4.1 read both as intended
	// (see the package comment, "Cancelling").
	stateCanceled = "canceled"
)

const (
	// taskTTL is how long a task can be read after its last change.
	taskTTL = 24 * time.Hour
	// maxTaskText bounds the answer kept for a task.
	maxTaskText = 1 << 20
	// deadlineGrace is added to a run's time limit before a task that is
	// still "working" is taken for abandoned.
	deadlineGrace = time.Minute
	saveTimeout   = 10 * time.Second

	// defaultCancelPoll is how often a run looks in the store for a
	// cancellation requested through another replica.
	defaultCancelPoll = 2 * time.Second
	// defaultCancelWait is how long tasks/cancel waits for the run to end
	// before it answers with the task as it is.
	defaultCancelWait = 10 * time.Second
	// minCancelFlagTTL is the shortest time a cancellation request is kept.
	minCancelFlagTTL = time.Minute
)

// taskRecord is the stored state of a task. It holds no identity: the owner
// is part of the key it is stored under.
type taskRecord struct {
	ID        string    `json:"id"`
	ContextID string    `json:"context_id"`
	State     string    `json:"state"`
	Text      string    `json:"text,omitempty"`
	Error     string    `json:"error,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	// Deadline is when a task still working is considered abandoned.
	Deadline time.Time `json:"deadline"`
}

func (t taskRecord) terminal() bool {
	return t.State == stateCompleted || t.State == stateFailed || t.State == stateCanceled
}

// run is a task in progress in this replica.
type run struct {
	done chan struct{}
	// stop ends the run's context.
	stop context.CancelFunc
	// canceled is set when the owner asked to cancel the task, before stop
	// is called: the end of the run is then "canceled", not "failed".
	canceled atomic.Bool

	mu      sync.Mutex
	rec     taskRecord
	changed chan struct{}
}

// snapshot returns the current state and a channel closed at the next change.
func (r *run) snapshot() (taskRecord, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.rec, r.changed
}

func (r *run) update(now time.Time, fn func(*taskRecord)) taskRecord {
	r.mu.Lock()
	defer r.mu.Unlock()

	fn(&r.rec)
	r.rec.UpdatedAt = now

	close(r.changed)
	r.changed = make(chan struct{})

	return r.rec
}

// requestCancel ends the run on behalf of its owner.
func (r *run) requestCancel() {
	r.canceled.Store(true)
	r.stop()
}

// cancelKey is where a cancellation of the task is requested in the store,
// for the replica that runs it. Like taskKey it is a digest that includes the
// owner key, so only the owner can produce it.
func cancelKey(ownerKey, agentName, taskID string) string {
	sum := sha256.Sum256([]byte("a2a-task-cancel\x00" + ownerKey + "\x00" + agentName + "\x00" + taskID))

	return "a2a:cancel:" + hex.EncodeToString(sum[:])
}

func taskKey(ownerKey, agentName, taskID string) string {
	sum := sha256.Sum256([]byte("a2a-task\x00" + ownerKey + "\x00" + agentName + "\x00" + taskID))

	return "a2a:task:" + hex.EncodeToString(sum[:])
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}

	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// start begins a run for the principal and returns once the agent service
// has accepted it, or with the service's refusal. The run is detached from
// the request: it ends when the agent answers, at the run time limit, or
// when the handler is closed.
func (h *Handler) start(ctx context.Context, p *core.Principal, name, text, contextID string) (*run, error) {
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.runTimeout)
	stop := context.AfterFunc(h.base, cancel)

	r := &run{done: make(chan struct{}), stop: cancel, changed: make(chan struct{})}
	key := taskKey(p.OwnerKey, name, "")
	started := make(chan error, 1)

	go func() {
		defer cancel()
		defer stop()
		defer close(r.done)

		accepted := false

		err := h.agents.Invoke(runCtx, name, text, contextID, func(ev agent.Event) {
			switch ev.Kind {
			case agent.EventConversation:
				id := core.NewID()
				key = taskKey(p.OwnerKey, name, id)

				rec := r.update(h.now(), func(t *taskRecord) {
					t.ID = id
					t.ContextID = ev.Conversation
					t.State = stateWorking
					t.Deadline = h.now().Add(h.runTimeout + deadlineGrace)
				})

				h.mu.Lock()
				h.runs[key] = r
				h.mu.Unlock()

				h.save(runCtx, key, rec)

				go h.watchCancel(runCtx, r, cancelKey(p.OwnerKey, name, id))

				accepted = true
				started <- nil
			case agent.EventText:
				r.update(h.now(), func(t *taskRecord) {
					room := maxTaskText - len(t.Text)
					if room <= 0 {
						return
					}

					if len(ev.Text) > room {
						ev.Text = ev.Text[:room]
					}

					t.Text += ev.Text
				})
			case agent.EventDone:
				r.update(h.now(), func(t *taskRecord) {
					t.State = stateCompleted

					switch {
					case ev.Error == "":
					case r.canceled.Load():
						// The error is the cancellation itself.
						t.State = stateCanceled
					default:
						t.State = stateFailed
						t.Error = ev.Error
					}
				})
			}
		})

		if !accepted {
			if err == nil {
				err = errNotStarted
			}

			started <- err

			return
		}

		rec, _ := r.snapshot()
		if !rec.terminal() {
			// The service returned without a done event.
			rec = r.update(h.now(), func(t *taskRecord) {
				if r.canceled.Load() {
					t.State = stateCanceled

					return
				}

				t.State = stateFailed
				t.Error = "the agent did not finish"
			})
		}

		// Store the final state before the run is forgotten, so that a
		// tasks/get never falls between the two.
		h.save(runCtx, key, rec)

		h.mu.Lock()
		delete(h.runs, key)
		h.mu.Unlock()
	}()

	err := <-started
	if err != nil {
		return nil, err
	}

	return r, nil
}

// watchCancel ends the run when its owner asked another replica to cancel the
// task: that replica cannot reach the run, so it leaves the request in the
// store and the run looks for it until it ends.
func (h *Handler) watchCancel(ctx context.Context, r *run, key string) {
	ticker := time.NewTicker(h.cancelPoll)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		// A store that cannot be read is tried again at the next tick.
		requested, err := h.store.Revoked(ctx, key)
		if err == nil && requested {
			r.requestCancel()

			return
		}
	}
}

// cancelRun ends the principal's task of this agent and returns it as it is when
// the run has ended, or after cancelWait at the latest. cancelable is false
// when the task had already reached a final state by itself.
//
// A run in this replica is ended directly. A run in another replica is asked
// to end through the store and notices within its poll interval; if that
// replica is gone the request has no effect and the task is reported failed
// once its deadline passes, as before.
func (h *Handler) cancelRun(
	ctx context.Context, p *core.Principal, name, id string,
) (rec taskRecord, cancelable bool, err error) {
	if !validID(id) {
		return taskRecord{}, false, core.NotFound("task")
	}

	key := taskKey(p.OwnerKey, name, id)

	h.mu.Lock()
	r, live := h.runs[key]
	h.mu.Unlock()

	timer := time.NewTimer(h.cancelWait)
	defer timer.Stop()

	if live {
		rec, _ = r.snapshot()
		if rec.terminal() {
			return rec, false, nil
		}

		r.requestCancel()

		select {
		case <-r.done:
		case <-timer.C:
		case <-ctx.Done():
		}

		rec, _ = r.snapshot()

		return rec, rec.State == stateCanceled || !rec.terminal(), nil
	}

	rec, err = h.loadTask(ctx, p, name, id)
	if err != nil {
		return taskRecord{}, false, err
	}

	if rec.terminal() || h.now().After(rec.Deadline) {
		return rec, false, nil
	}

	err = h.store.Revoke(ctx, cancelKey(p.OwnerKey, name, id), max(rec.Deadline.Sub(h.now()), minCancelFlagTTL))
	if err != nil {
		return taskRecord{}, false, core.AsError(err)
	}

	ticker := time.NewTicker(max(h.cancelPoll/4, time.Millisecond))
	defer ticker.Stop()

	for !rec.terminal() {
		select {
		case <-ticker.C:
		case <-timer.C:
			return rec, true, nil
		case <-ctx.Done():
			return rec, true, nil
		}

		next, lerr := h.loadTask(ctx, p, name, id)
		if lerr == nil {
			rec = next
		}
	}

	return rec, rec.State == stateCanceled, nil
}

// save writes the task to the store. The run's own context may already be
// over, so it uses a short one of its own.
func (h *Handler) save(ctx context.Context, key string, rec taskRecord) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()

	err = h.store.PutOnce(ctx, key, raw, taskTTL)
	if err != nil {
		h.log.WarnContext(ctx, "a2a: the task state could not be stored", "error", err)
	}
}

// loadTask returns the principal's task of this agent: from the run when it
// is in progress here, otherwise from the store. A task of another principal
// or of another agent is NotFound.
func (h *Handler) loadTask(ctx context.Context, p *core.Principal, name, id string) (taskRecord, error) {
	if !validID(id) {
		return taskRecord{}, core.NotFound("task")
	}

	key := taskKey(p.OwnerKey, name, id)

	h.mu.Lock()
	r, live := h.runs[key]
	h.mu.Unlock()

	if live {
		rec, _ := r.snapshot()

		return rec, nil
	}

	raw, err := h.store.PeekOnce(ctx, key)
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return taskRecord{}, core.NotFound("task")
		}

		return taskRecord{}, core.AsError(err)
	}

	var rec taskRecord

	err = json.Unmarshal(raw, &rec)
	if err != nil || rec.ID != id {
		return taskRecord{}, core.NotFound("task")
	}

	return rec, nil
}
