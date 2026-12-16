package identity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc/metadata"

	"github.com/aws300/agentbox/backend/internal/core"
)

const wantChallenge = `Bearer resource_metadata="https://agentbox.test/.well-known/oauth-protected-resource"`

func TestMiddleware(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	token := e.sign(e.base())

	var seen *core.Principal

	h := e.v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = core.PrincipalFrom(r.Context())

		w.WriteHeader(http.StatusNoContent)
	}))

	do := func(target string, auth ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, http.NoBody)
		for _, a := range auth {
			r.Header.Add("Authorization", a)
		}

		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)

		return w
	}

	w := do("/ws", "Bearer "+token)
	if w.Code != http.StatusNoContent || seen == nil || seen.Subject != "u_8f3k2" {
		t.Fatalf("status %d principal %+v", w.Code, seen)
	}

	if w = do("/ws", "bearer "+token); w.Code != http.StatusNoContent {
		t.Fatalf("the scheme is case-insensitive: %d", w.Code)
	}

	seen = nil

	rejected := map[string][]string{
		"no header":         nil,
		"basic":             {"Basic " + token},
		"no scheme":         {token},
		"empty token":       {"Bearer "},
		"two headers":       {"Bearer " + token, "Bearer " + token},
		"token with spaces": {"Bearer " + token + " extra"},
		"bad token":         {"Bearer " + token + "x"},
	}

	for name, auth := range rejected {
		w = do("/ws", auth...)
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != wantChallenge {
			t.Errorf("%s: status %d, challenge %q", name, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}

	// A token in the query string is never read.
	w = do("/ws?access_token=" + token + "&token=" + token)
	if w.Code != http.StatusUnauthorized || seen != nil {
		t.Fatalf("a query-string token was accepted: %d", w.Code)
	}

	var body struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}

	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Code != 16 || body.Message == "" {
		t.Fatalf("body %s: %v", w.Body.String(), err)
	}

	e.store.Fail = true

	w = do("/ws", "Bearer "+token)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" ||
		w.Header().Get("WWW-Authenticate") != "" || seen != nil {
		t.Fatalf("store down: status %d headers %v", w.Code, w.Header())
	}
}

func TestAuthFunc(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	auth := e.v.AuthFunc()

	in := func(values ...string) context.Context {
		return metadata.NewIncomingContext(context.Background(), metadata.MD{"authorization": values})
	}

	ctx, err := auth(in("Bearer " + e.sign(e.base())))
	if err != nil {
		t.Fatal(err)
	}

	p, err := core.MustPrincipal(ctx)
	if err != nil || p.Kind != core.KindUser {
		t.Fatalf("principal %+v: %v", p, err)
	}

	for name, c := range map[string]context.Context{
		"no metadata": context.Background(),
		"no header":   in(),
		"bad token":   in("Bearer nope"),
		"two values":  in("Bearer a", "Bearer b"),
	} {
		ctx, err = auth(c)
		wantCode(t, err, core.CodeUnauthenticated)

		if _, ok := core.PrincipalFrom(ctx); ok {
			t.Errorf("%s: a rejected call carries a principal", name)
		}
	}

	e.store.Fail = true

	_, err = auth(in("Bearer " + e.sign(e.base())))
	wantCode(t, err, core.CodeUnavailable)
}

func TestChallenge(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)

	for status, want := range map[int]string{
		http.StatusUnauthorized: wantChallenge,
		http.StatusForbidden:    "",
		http.StatusOK:           "",
	} {
		h := e.v.Challenge(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)

			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}))

		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/agentbox.v1.Boxes/Create", http.NoBody))

		if w.Code != status || w.Header().Get("WWW-Authenticate") != want || !w.Flushed {
			t.Errorf("status %d: got %d, challenge %q", status, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}

	// A challenge already set by the handler is kept.
	h := e.v.Challenge(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", "Custom")
		w.WriteHeader(http.StatusUnauthorized)
	}))

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", http.NoBody))

	if w.Header().Get("WWW-Authenticate") != "Custom" {
		t.Fatal("an existing challenge was overwritten")
	}
}

func TestMetadataHandler(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	h := e.v.MetadataHandler()

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, MetadataPath, http.NoBody))

	var doc struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
		Scopes   []string `json:"scopes_supported"`
		Methods  []string `json:"bearer_methods_supported"`
	}

	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}

	if w.Code != http.StatusOK || doc.Resource != testAudience ||
		len(doc.Servers) != 1 || doc.Servers[0] != issuerA ||
		len(doc.Methods) != 1 || doc.Methods[0] != "header" || len(doc.Scopes) != 7 {
		t.Fatalf("status %d document %+v", w.Code, doc)
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, MetadataPath, http.NoBody))

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", w.Code)
	}
}
