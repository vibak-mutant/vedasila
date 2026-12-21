package embedder

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestStartupFallbackReturnsToDedicatedPool(t *testing.T) {
	var searchUp atomic.Bool
	var indexUp atomic.Bool
	indexUp.Store(true)
	pool := func(up *atomic.Bool, value int) *Embedder {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !up.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if r.URL.Path == "/embed" {
				fmt.Fprintf(w, "[[%d]]", value)
			}
		}))
		t.Cleanup(srv.Close)
		return New(Options{BaseURL: srv.URL, Backend: BackendTEI})
	}
	search, index := pool(&searchUp, 1), pool(&indexUp, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	search.UseStartupFallback(ctx, index)
	check := func(want float32) {
		t.Helper()
		got, err := search.EmbedQuery(ctx, "test")
		if err != nil || len(got) != 1 || got[0] != want {
			t.Fatalf("want %v got %v error %v", want, got, err)
		}
	}
	check(2)
	searchUp.Store(true)
	limit := time.Now().Add(3 * time.Second)
	for search.startupFallback.Load() != nil && time.Now().Before(limit) {
		time.Sleep(10 * time.Millisecond)
	}
	check(1)
}
