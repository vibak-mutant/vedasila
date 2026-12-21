package embedder

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// newTestEmbedder points a TEI embedder at srv with no backoff delay.
func newTestEmbedder(t *testing.T, srv *httptest.Server) *Embedder {
	t.Helper()
	e := New(Options{Backend: BackendTEI, BaseURL: srv.URL, PoolLabel: "test"})
	e.retryBase = 0
	return e
}

func teiOK(w http.ResponseWriter, r *http.Request) {
	var req teiEmbedRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	out := make([][]float32, len(req.Inputs))
	for i := range out {
		out[i] = []float32{float32(i), 1}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func TestEmbedRetryPolicy(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		wantCalls int32
		wantErr   bool
	}{
		{name: "503 is retried", status: http.StatusServiceUnavailable, wantCalls: 2},
		{name: "500 is retried", status: http.StatusInternalServerError, wantCalls: 2},
		{name: "429 is retried", status: http.StatusTooManyRequests, wantCalls: 2},
		{name: "400 is not retried", status: http.StatusBadRequest, wantCalls: 1, wantErr: true},
		{name: "413 is not retried", status: http.StatusRequestEntityTooLarge, wantCalls: 1, wantErr: true},
		{name: "422 is not retried", status: http.StatusUnprocessableEntity, wantCalls: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// The first call fails with the status under test, later ones succeed.
				if calls.Add(1) == 1 {
					http.Error(w, "rejected: input too long", tt.status)
					return
				}
				teiOK(w, r)
			}))
			defer srv.Close()

			vecs, err := newTestEmbedder(t, srv).Embed(context.Background(), []string{"a", "b"})
			if got := calls.Load(); got != tt.wantCalls {
				t.Errorf("calls = %d, want %d", got, tt.wantCalls)
			}
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				if strings.Contains(err.Error(), "input too long") || !strings.Contains(err.Error(), strconv.Itoa(tt.status)) {
					t.Errorf("expected status only: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Embed: %v", err)
			}
			if len(vecs) != 2 {
				t.Errorf("got %d vectors, want 2", len(vecs))
			}
		})
	}
}

func TestEmbedGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()

	_, err := newTestEmbedder(t, srv).Embed(context.Background(), []string{"a"})
	if err == nil {
		t.Fatal("expected error")
	}
	if got := calls.Load(); got != maxAttempts {
		t.Errorf("calls = %d, want %d", got, maxAttempts)
	}
}

func TestEmbedTransportErrorRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			// Drop the connection without an answer.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("hijack unsupported")
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		teiOK(w, r)
	}))
	defer srv.Close()

	if _, err := newTestEmbedder(t, srv).Embed(context.Background(), []string{"a"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("calls = %d, want 2", got)
	}
}

func TestEmbedInflightReleasedAfterBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(teiOK))
	defer srv.Close()
	e := newTestEmbedder(t, srv)
	if _, err := e.Embed(context.Background(), []string{"a"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if got := e.fallbackEP.inflight.Load(); got != 0 {
		t.Errorf("inflight = %d after completed request, want 0", got)
	}
}

func TestPodSchemePort(t *testing.T) {
	tests := []struct {
		baseURL    string
		backend    Backend
		wantScheme string
		wantPort   string
	}{
		{"http://tei-router.example.org:11436", BackendTEI, "http", "11436"},
		{"http://ollama.example.org:11434", BackendOllama, "http", "11434"},
		{"http://ollama.example.org", BackendOllama, "http", "11434"},
		{"http://tei.example.org", BackendTEI, "http", "11436"},
		// The Service port in BaseURL is not the pod port.
		{"http://ollama-router.example.org:8080", BackendOllama, "http", "11434"},
		{"https://tei.example:8443", BackendTEI, "https", "11436"},
		{"", BackendOllama, "http", "11434"},
	}
	for _, tt := range tests {
		scheme, port := podSchemePort(tt.baseURL, tt.backend)
		if scheme != tt.wantScheme || port != tt.wantPort {
			t.Errorf("podSchemePort(%q, %s) = %s, %s; want %s, %s",
				tt.baseURL, tt.backend, scheme, port, tt.wantScheme, tt.wantPort)
		}
	}
}
