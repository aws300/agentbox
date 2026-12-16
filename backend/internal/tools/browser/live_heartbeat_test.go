package browser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"
	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

// TestLiveHeartbeatKeepsHumanControl: against real AWS, a browser a person
// took over stays theirs (automation stream DISABLED) while the view page
// sends heartbeats, for longer than the grace; without heartbeats one reaper
// sweep after the grace returns control without calling AWS, and the next
// CDP connection of the agent resumes the stream (ENABLED) and works.
//
// It waits in real time, about three and a half minutes.
//
//	AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test -run TestLiveHeartbeat -v -timeout 10m ./internal/tools/browser/
func TestLiveHeartbeatKeepsHumanControl(t *testing.T) { //nolint:paralleltest // real AWS sessions; keep them few and sequential
	e := newLiveEnv(t)

	cfg := &config.Config{
		Server: config.Server{PublicURL: "https://agentbox.example.test", ViewPageURL: "https://view.example.test"},
		AWS:    config.AWS{Region: e.region},
		Environments: []config.Environment{{
			Name: "browser", Backend: config.BackendBrowser, Version: "1",
			MaxSessionTTL: config.Duration(15 * time.Minute),
		}},
	}

	store := coretest.NewStore()
	auditor := &coretest.Auditor{}
	svc := NewService(cfg, store, &coretest.Authorizer{}, &coretest.AWS{Cfg: e.cfg}, auditor)
	reaper := NewReaper(svc, time.Hour)

	name := "live-" + core.NewID()[:8]
	bot, alice := agent(name), person(name)
	bot.ExpiresAt = time.Now().Add(time.Hour)
	alice.ExpiresAt = bot.ExpiresAt

	ctx, cancel := context.WithTimeout(core.WithPrincipal(context.Background(), bot), 8*time.Minute)
	defer cancel()

	actx := core.WithPrincipal(ctx, alice)

	// Registered before anything is started: whatever is left is stopped.
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(core.WithPrincipal(context.Background(), bot), time.Minute)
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

		if n := store.Held(bot.QuotaKey, core.RecordBrowser); n != 0 {
			t.Errorf("cleanup: %d quota slots still held", n)
		}
	})

	b, err := svc.Start(ctx, StartRequest{})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	record := func() *core.Record {
		rec, gerr := store.Get(ctx, bot.OwnerKey, core.RecordBrowser, b.ID)
		if gerr != nil {
			t.Fatalf("record: %v", gerr)
		}

		return rec
	}

	stream := func() types.AutomationStreamStatus {
		rec := record()

		got, gerr := e.client.data.GetBrowserSession(ctx, &bedrockagentcore.GetBrowserSessionInput{
			BrowserIdentifier: aws.String(rec.Downstream[dsBrowser]),
			SessionId:         aws.String(rec.Downstream[dsSessionID]),
		})
		if gerr != nil || got.Streams == nil || got.Streams.AutomationStream == nil {
			t.Fatalf("GetBrowserSession: %v", gerr)
		}

		return got.Streams.AutomationStream.StreamStatus
	}

	// The CDP proxy, with the agent's principal as the token middleware
	// would put it.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.CDPHandler().ServeHTTP(w, r.WithContext(core.WithPrincipal(r.Context(), bot)))
	}))
	defer proxy.Close()

	connect := func() (*websocket.Conn, int) {
		conn, resp, derr := websocket.Dial(ctx, "ws"+strings.TrimPrefix(proxy.URL, "http")+"/v1/browsers/"+b.ID+"/cdp", nil)

		status := 0
		if resp != nil {
			status = resp.StatusCode
		}

		if derr != nil {
			return nil, status
		}

		conn.SetReadLimit(defaultMessageLimit)

		return conn, status
	}

	// 1. The person opens the view and takes the browser over.
	page, _, err := svc.RequestLiveView(ctx, b.ID)
	if err != nil {
		t.Fatalf("request live view: %v", err)
	}

	lv, err := svc.RedeemLiveView(actx, page[strings.LastIndex(page, "/")+1:])
	if err != nil {
		t.Fatalf("redeem: %v", core.AsError(err).Message)
	}

	handle := lv.ControlHandle

	got, err := svc.SetBrowserControl(actx, handle, ControlHuman)
	if err != nil || got != ControlHuman {
		t.Fatalf("take over: %v, %s", err, got)
	}

	if s := stream(); s != types.AutomationStreamStatusDisabled {
		t.Fatalf("after the takeover the automation stream is %s", s)
	}

	// 2. With heartbeats, for longer than the grace, it stays theirs.
	for i := range 4 {
		time.Sleep(25 * time.Second)

		st, herr := svc.Heartbeat(actx, handle)
		if herr != nil || st.Ended || st.Control != ControlHuman {
			t.Fatalf("heartbeat %d: %+v, %v", i, st, herr)
		}

		reaper.Sweep(ctx)
	}

	if rec := record(); rec.State != core.StateReady || rec.Meta[metaControl] != controlHuman {
		t.Fatalf("with heartbeats: state %s, control %s", rec.State, rec.Meta[metaControl])
	}

	if s := stream(); s != types.AutomationStreamStatusDisabled {
		t.Fatalf("with heartbeats the automation stream is %s", s)
	}

	if _, status := connect(); status != http.StatusUnprocessableEntity {
		t.Fatalf("a CDP upgrade under human control: status %d, want 422", status)
	}

	t.Log("100 s of heartbeats: control stayed HUMAN, automation stream DISABLED")

	// 3. The page is gone: after the grace one sweep returns control.
	time.Sleep(viewGrace + 5*time.Second)
	reaper.Sweep(ctx)

	rec := record()
	if rec.State != core.StateReady || rec.Meta[metaControl] != controlAgent || rec.Meta[metaResume] == "" {
		t.Fatalf("after the grace: state %s, meta %v", rec.State, rec.Meta)
	}

	st, err := svc.Heartbeat(actx, handle)
	if err != nil || st.Ended || st.Control != ControlAgent {
		t.Fatalf("heartbeat after the return: %+v, %v", st, err)
	}

	// The reaper did not touch AWS: the stream is still paused there.
	t.Logf("after the sweep: control AGENT, automation stream at AWS %s", stream())

	// 4. The agent connects: the stream is resumed and CDP works.
	conn, status := connect()
	if conn == nil {
		t.Fatalf("a CDP upgrade after the return of control: status %d", status)
	}

	defer func() { _ = conn.CloseNow() }()

	if s := stream(); s != types.AutomationStreamStatusEnabled {
		t.Fatalf("after the agent connected the automation stream is %s", s)
	}

	version, err := cdpCall(ctx, conn, 1, "Browser.getVersion")
	if err != nil || !strings.Contains(string(version), "product") {
		t.Fatalf("Browser.getVersion after the return of control: %v", err)
	}

	if record().Meta[metaResume] != "" {
		t.Fatal("the record still asks for a resume")
	}

	t.Log("the agent's CDP connection resumed the stream (ENABLED) and Browser.getVersion answered")

	var returned bool

	for _, ev := range auditor.All() {
		if ev.Background && ev.Action == core.ActionBrowserControl && ev.Reason == "control_returned_view_gone" {
			returned = true
		}
	}

	if !returned {
		t.Fatal("the return of control was not audited")
	}
}
