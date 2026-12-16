package browser

import (
	"context"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

// TestLiveReaperStopsIdleBrowser: a browser nobody uses is stopped by one
// reaper sweep once its idle timeout has passed, the session is over at AWS
// and the quota slot is free; and a session that AWS ended behind agentbox's
// back is recorded as stopped when that is noticed.
//
//	AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test -run TestLiveReaper -v ./internal/tools/browser/
func TestLiveReaperStopsIdleBrowser(t *testing.T) { //nolint:paralleltest // real AWS sessions; keep them few and sequential
	e := newLiveEnv(t)

	const idle = 10 * time.Second

	cfg := &config.Config{
		Server: config.Server{PublicURL: "https://agentbox.example.test"},
		AWS:    config.AWS{Region: e.region},
		Environments: []config.Environment{{
			Name: "browser", Backend: config.BackendBrowser, Version: "1",
			MaxSessionTTL: config.Duration(10 * time.Minute), DefaultIdleTimeout: config.Duration(idle),
		}},
	}

	store := coretest.NewStore()
	svc := NewService(cfg, store, &coretest.Authorizer{}, &coretest.AWS{Cfg: e.cfg}, &coretest.Auditor{})
	reaper := NewReaper(svc, time.Hour)

	p := coretest.Principal("live-" + core.NewID()[:8])
	p.ExpiresAt = time.Now().Add(time.Hour)

	ctx, cancel := context.WithTimeout(core.WithPrincipal(context.Background(), p), 3*time.Minute)
	defer cancel()

	// Registered before anything is started: whatever is left is stopped.
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(core.WithPrincipal(context.Background(), p), time.Minute)
		defer ccancel()

		left, err := svc.List(cctx)
		if err != nil {
			t.Errorf("cleanup: list browsers: %v", err)
		}

		for _, b := range left {
			got, serr := svc.Stop(cctx, b.ID, "")
			if serr != nil || got.State != core.StateStopped {
				t.Errorf("cleanup: stop browser %s: %+v, %v", b.ID, got, serr)
			}
		}

		if n := store.Held(p.QuotaKey, core.RecordBrowser); n != 0 {
			t.Errorf("cleanup: %d quota slots still held", n)
		}
	})

	session := func(id string) (browserID, sessionID string) {
		rec, err := store.Get(ctx, p.OwnerKey, core.RecordBrowser, id)
		if err != nil {
			t.Fatalf("record: %v", err)
		}

		return rec.Downstream[dsBrowser], rec.Downstream[dsSessionID]
	}

	ended := func(id string) bool {
		browserID, sessionID := session(id)

		over, err := e.client.SessionEnded(ctx, browserID, sessionID)
		if err != nil {
			t.Fatalf("SessionEnded: %v", err)
		}

		return over
	}

	// 1. Idle.
	b, err := svc.Start(ctx, StartRequest{})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	if ended(b.ID) {
		t.Fatal("the session of a new browser is not running")
	}

	if n := reaper.Sweep(ctx); n != 0 {
		t.Fatalf("the sweep handled %d records while the browser was fresh", n)
	}

	time.Sleep(idle + 2*time.Second)
	reaper.Sweep(ctx)

	got, err := svc.Get(ctx, b.ID)
	if err != nil || got.State != core.StateStopped || store.Held(p.QuotaKey, core.RecordBrowser) != 0 {
		t.Fatalf("after the sweep: %+v, %v, slots %d", got, err, store.Held(p.QuotaKey, core.RecordBrowser))
	}

	deadline := time.Now().Add(time.Minute)
	for !ended(b.ID) {
		if time.Now().After(deadline) {
			t.Fatal("the session of a reaped browser is still running at AWS")
		}

		time.Sleep(2 * time.Second)
	}

	// 2. Ended at AWS behind the record.
	b, err = svc.Start(ctx, StartRequest{})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	browserID, sessionID := session(b.ID)

	_, err = e.client.StopSession(ctx, browserID, sessionID, newClientToken())
	if err != nil {
		t.Fatalf("stop the session at AWS: %v", err)
	}

	rec, err := store.Get(ctx, p.OwnerKey, core.RecordBrowser, b.ID)
	if err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(time.Minute)
	for !svc.sessionGone(ctx, p, rec) {
		if time.Now().After(deadline) {
			t.Fatal("a session stopped at AWS was not found ended")
		}

		time.Sleep(2 * time.Second)
	}

	got, err = svc.Get(ctx, b.ID)
	if err != nil || got.State != core.StateStopped || store.Held(p.QuotaKey, core.RecordBrowser) != 0 {
		t.Fatalf("after the session ended at AWS: %+v, %v, slots %d", got, err, store.Held(p.QuotaKey, core.RecordBrowser))
	}
}
