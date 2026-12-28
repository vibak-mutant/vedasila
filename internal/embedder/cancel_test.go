package embedder

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/vibak-mutant/vedasila/internal/metrics"
)

// A request which its caller cancels is no failure of the backend, also while
// the body of the answer is read. One which runs out of time is.
func TestEndedRequestStatus(t *testing.T) {
	samples := func(pool, status string) uint64 {
		t.Helper()
		var m dto.Metric
		if err := metrics.EmbedRequestDuration.WithLabelValues(pool, status).(prometheus.Histogram).Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetHistogram().GetSampleCount()
	}
	for _, backend := range []Backend{BackendTEI, BackendOllama} {
		for _, moment := range []string{"before the answer", "in the body"} {
			for _, end := range []string{"cancel", "timeout"} {
				t.Run(string(backend)+" "+end+" "+moment, func(t *testing.T) {
					reached := make(chan struct{}, maxAttempts)
					stop := make(chan struct{})
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if moment == "in the body" {
							_, _ = w.Write([]byte(`{"embeddings":[[`))
							w.(http.Flusher).Flush()
						}
						reached <- struct{}{}
						<-stop
					}))
					defer srv.Close()
					defer close(stop)
					pool := t.Name()
					e := New(Options{Backend: backend, BaseURL: srv.URL, PoolLabel: pool})
					ctx, cancel := context.WithCancel(t.Context())
					want, other, cause := "cancelled", "error", context.Canceled
					if end == "timeout" {
						ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
						want, other, cause = "error", "cancelled", context.DeadlineExceeded
					}
					defer cancel()
					if end == "cancel" {
						go func() {
							<-reached
							// The headers are on their way to the client.
							time.Sleep(100 * time.Millisecond)
							cancel()
						}()
					}
					_, err := e.EmbedQuery(ctx, "a")
					if !errors.Is(err, cause) {
						t.Errorf("error %v, want %v", err, cause)
					}
					if samples(pool, want) != 1 || samples(pool, other) != 0 {
						t.Errorf("%s %d, %s %d", want, samples(pool, want), other, samples(pool, other))
					}
				})
			}
		}
	}
}
