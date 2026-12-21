package embedder

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbeddingPrivacy(t *testing.T) {
	dst := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected redirected request") }))
	defer dst.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dst.URL, http.StatusTemporaryRedirect)
	}))
	defer src.Close()
	e := newTestEmbedder(t, src)
	e.baseURL += "/CANARY"
	e.fallbackEP.url = e.baseURL
	check := func() {
		_, err := e.EmbedQuery(t.Context(), "CANARY")
		if err == nil || strings.Contains(err.Error(), "CANARY") {
			t.Fatal("request succeeded or exposed private data")
		}
	}
	check()
	src.Close()
	check()
}

func TestIsBackendFailure(t *testing.T) {
	for _, tt := range []struct {
		status int
		want   bool
	}{
		{http.StatusTemporaryRedirect, true},
		{http.StatusPermanentRedirect, true},
		{http.StatusBadRequest, false},
		{http.StatusRequestEntityTooLarge, false},
		{http.StatusUnprocessableEntity, false},
		{http.StatusTooManyRequests, true},
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
	} {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "nope", tt.status)
			}))
			defer srv.Close()
			_, err := newTestEmbedder(t, srv).EmbedDocs(context.Background(), []string{"a"})
			if err == nil {
				t.Fatal("expected error")
			}
			if got := IsBackendFailure(err); got != tt.want {
				t.Fatalf("IsBackendFailure(%v) = %v, want %v", err, got, tt.want)
			}
		})
	}

	// Transport failure: nothing listens on a closed server's address.
	srv := httptest.NewServer(http.HandlerFunc(teiOK))
	url := srv.URL
	srv.Close()
	e := New(Options{Backend: BackendTEI, BaseURL: url, PoolLabel: "test"})
	e.retryBase = 0
	if _, err := e.EmbedDocs(context.Background(), []string{"a"}); err == nil || !IsBackendFailure(err) {
		t.Fatalf("transport error: IsBackendFailure(%v) = false", err)
	}

	if !IsBackendFailure(fmt.Errorf("wrapped: %w", context.DeadlineExceeded)) {
		t.Fatal("deadline must count as backend failure")
	}
	if IsBackendFailure(errors.New("embedder returned 1 vectors for 2 inputs")) {
		t.Fatal("unclassified error must not count as backend failure")
	}
}
