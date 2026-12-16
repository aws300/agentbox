package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// chunked hides the length of a body, so the request is sent chunked.
type chunked struct{ io.Reader }

func TestRESTBodyLimit(t *testing.T) {
	t.Parallel()

	const limit = 16

	var read int

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		read = len(b)

		if err != nil {
			// What grpcmux does with a body it cannot read.
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		w.WriteHeader(http.StatusOK)
	})
	h := restBodyLimit(limit)(next)

	tests := []struct {
		name   string
		path   string
		body   io.Reader
		status int
	}{
		{"within the limit", "/v1/boxes", strings.NewReader(strings.Repeat("a", limit)), http.StatusOK},
		{"declared length over the limit", "/v1/boxes", strings.NewReader(strings.Repeat("a", limit+1)),
			http.StatusRequestEntityTooLarge},
		{"chunked over the limit", "/v1/boxes", chunked{strings.NewReader(strings.Repeat("a", limit+1))},
			http.StatusBadRequest},
		{"chunked within the limit", "/v1/boxes", chunked{strings.NewReader("a")}, http.StatusOK},
		{"not a REST route", "/mcp", strings.NewReader(strings.Repeat("a", limit+1)), http.StatusOK},
		{"Connect keeps its own error", "/agentbox.v1.BoxService/CreateBox",
			strings.NewReader(strings.Repeat("a", limit+1)), http.StatusOK},
	}

	//nolint:paralleltest // the cases share the read counter
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			read = -1

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, tc.body))

			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.status, rec.Body.String())
			}

			if tc.status != http.StatusRequestEntityTooLarge {
				return
			}

			if read != -1 {
				t.Errorf("an oversized request reached the handler")
			}

			if got := rec.Body.String(); !strings.Contains(got, `"error":"invalid_argument"`) {
				t.Errorf("body = %q", got)
			}
		})
	}
}

func TestRESTBodyLimitDefault(t *testing.T) {
	t.Parallel()

	h := restBodyLimit(0)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/boxes", strings.NewReader("{}"))
	req.ContentLength = defaultRESTBodyBytes + 1

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
}
