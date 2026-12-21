package reranker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func rerankOK(w http.ResponseWriter, order []int) {
	out := make([]rerankResult, len(order))
	for rank, idx := range order {
		out[rank] = rerankResult{Index: idx, Score: 1.0 - float64(rank)*0.1}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func infoOK(w http.ResponseWriter, model string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"model_id": model})
}

func newTestClient(t *testing.T, srv *httptest.Server, timeout time.Duration) *Client {
	t.Helper()
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return New(Options{URL: srv.URL, Timeout: timeout, HTTPClient: srv.Client()})
}

func TestFailoverPrefersGPU(t *testing.T) {
	var cpuHits atomic.Int32
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "gpu")
			return
		}
		rerankOK(w, []int{1, 0})
	}))
	defer gpu.Close()
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cpuHits.Add(1)
		rerankOK(w, []int{0, 1})
	}))
	defer cpu.Close()

	f := NewFailover(FailoverOptions{
		GPU: newTestClient(t, gpu, 0),
		CPU: newTestClient(t, cpu, 0),
	})
	got, backend, err := f.Rank(context.Background(), "q", []string{"a", "b"})
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if backend != BackendGPU {
		t.Errorf("backend = %q, want gpu", backend)
	}
	if len(got) != 2 || got[0].Index != 1 {
		t.Errorf("gpu order lost: %+v", got)
	}
	if cpuHits.Load() != 0 {
		t.Errorf("CPU must not be called while GPU works, hits=%d", cpuHits.Load())
	}
}

func TestFailoverUsesCPUWhenGPUErrors(t *testing.T) {
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer gpu.Close()
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "cpu")
			return
		}
		rerankOK(w, []int{0, 1})
	}))
	defer cpu.Close()

	f := NewFailover(FailoverOptions{
		GPU:        newTestClient(t, gpu, 0),
		CPU:        newTestClient(t, cpu, 0),
		ProbeEvery: time.Hour,
	})
	got, backend, err := f.Rank(context.Background(), "q", []string{"a", "b"})
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if backend != BackendCPU {
		t.Errorf("backend = %q, want cpu", backend)
	}
	if len(got) != 2 || got[0].Index != 0 {
		t.Errorf("cpu order lost: %+v", got)
	}
}

func TestFailoverSkipsGPUDuringCooldown(t *testing.T) {
	var gpuRanks atomic.Int32
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		gpuRanks.Add(1)
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer gpu.Close()
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "cpu")
			return
		}
		rerankOK(w, []int{0})
	}))
	defer cpu.Close()

	f := NewFailover(FailoverOptions{
		GPU:        newTestClient(t, gpu, 0),
		CPU:        newTestClient(t, cpu, 0),
		ProbeEvery: time.Hour,
	})
	if _, backend, err := f.Rank(context.Background(), "q", []string{"a"}); err != nil || backend != BackendCPU {
		t.Fatalf("first Rank: backend=%s err=%v", backend, err)
	}
	afterFirst := gpuRanks.Load()
	if afterFirst == 0 {
		t.Fatal("first Rank must have hit GPU")
	}
	if _, backend, err := f.Rank(context.Background(), "q", []string{"a"}); err != nil || backend != BackendCPU {
		t.Fatalf("second Rank: backend=%s err=%v", backend, err)
	}
	if gpuRanks.Load() != afterFirst {
		t.Errorf("GPU Rank during cooldown: hits=%d after first, %d after second", afterFirst, gpuRanks.Load())
	}
}

func TestFailoverReturnsToGPUAfterProbe(t *testing.T) {
	var gpuUp atomic.Bool
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			if !gpuUp.Load() {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			infoOK(w, "gpu")
			return
		}
		if !gpuUp.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		rerankOK(w, []int{1, 0})
	}))
	defer gpu.Close()
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "cpu")
			return
		}
		rerankOK(w, []int{0, 1})
	}))
	defer cpu.Close()

	clock := newFakeClock()
	f := NewFailover(FailoverOptions{
		GPU:          newTestClient(t, gpu, 0),
		CPU:          newTestClient(t, cpu, 0),
		ProbeEvery:   20 * time.Millisecond,
		ProbeTimeout: 200 * time.Millisecond,
	})
	f.now = clock.Now
	if _, backend, err := f.Rank(context.Background(), "q", []string{"a", "b"}); err != nil || backend != BackendCPU {
		t.Fatalf("down Rank: backend=%s err=%v", backend, err)
	}

	gpuUp.Store(true)
	// Still inside the cooldown: GPU stays skipped even though it is back.
	if _, backend, err := f.Rank(context.Background(), "q", []string{"a", "b"}); err != nil || backend != BackendCPU {
		t.Fatalf("cooldown Rank: backend=%s err=%v", backend, err)
	}
	clock.Advance(40 * time.Millisecond)
	got, backend, err := f.Rank(context.Background(), "q", []string{"a", "b"})
	if err != nil {
		t.Fatalf("recovered Rank: %v", err)
	}
	if backend != BackendGPU {
		t.Errorf("backend = %q, want gpu after recovery", backend)
	}
	if len(got) != 2 || got[0].Index != 1 {
		t.Errorf("gpu order after recovery: %+v", got)
	}
}

func TestFailoverCPUCapsCandidatePool(t *testing.T) {
	var gotN atomic.Int32
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "cpu")
			return
		}
		var req struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotN.Store(int32(len(req.Texts)))
		order := make([]int, len(req.Texts))
		for i := range order {
			order[i] = i
		}
		rerankOK(w, order)
	}))
	defer cpu.Close()

	f := NewFailover(FailoverOptions{
		CPU:    newTestClient(t, cpu, 0),
		CPUMax: 16,
	})
	texts := make([]string, 50)
	for i := range texts {
		texts[i] = "x"
	}
	got, backend, err := f.Rank(context.Background(), "q", texts)
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if backend != BackendCPU {
		t.Errorf("backend = %q, want cpu", backend)
	}
	if gotN.Load() != 16 {
		t.Errorf("CPU saw %d texts, want 16", gotN.Load())
	}
	if len(got) != 16 {
		t.Errorf("ranked %d, want 16", len(got))
	}
}

func TestFailoverCPUOnly(t *testing.T) {
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "cpu")
			return
		}
		rerankOK(w, []int{0})
	}))
	defer cpu.Close()

	f := NewFailover(FailoverOptions{CPU: newTestClient(t, cpu, 0)})
	_, backend, err := f.Rank(context.Background(), "q", []string{"a"})
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if backend != BackendCPU {
		t.Errorf("backend = %q, want cpu", backend)
	}
}

func TestFailoverBothFail(t *testing.T) {
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer gpu.Close()
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer cpu.Close()

	f := NewFailover(FailoverOptions{
		GPU: newTestClient(t, gpu, 0),
		CPU: newTestClient(t, cpu, 0),
	})
	_, backend, err := f.Rank(context.Background(), "q", []string{"a"})
	if err == nil {
		t.Fatal("expected error when both backends fail")
	}
	if backend != BackendNone {
		t.Errorf("backend = %q, want none", backend)
	}
}

func TestFailoverGPUTimeoutDoesNotStarveCPU(t *testing.T) {
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "gpu")
			return
		}
		time.Sleep(400 * time.Millisecond)
		rerankOK(w, []int{0})
	}))
	defer gpu.Close()
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "cpu")
			return
		}
		rerankOK(w, []int{0})
	}))
	defer cpu.Close()

	f := NewFailover(FailoverOptions{
		GPU:        newTestClient(t, gpu, 50*time.Millisecond),
		CPU:        newTestClient(t, cpu, 500*time.Millisecond),
		ProbeEvery: time.Hour,
	})
	started := time.Now()
	_, backend, err := f.Rank(context.Background(), "q", []string{"a"})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if backend != BackendCPU {
		t.Errorf("backend = %q, want cpu after GPU timeout", backend)
	}
	if elapsed > 400*time.Millisecond {
		t.Errorf("failover too slow: %v (GPU timeout should not consume the CPU budget)", elapsed)
	}
}

func TestFailoverReadyCPUWhenGPUDown(t *testing.T) {
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer gpu.Close()
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		infoOK(w, "cpu")
	}))
	defer cpu.Close()

	f := NewFailover(FailoverOptions{
		GPU: newTestClient(t, gpu, 0),
		CPU: newTestClient(t, cpu, 0),
	})
	if err := f.Ready(context.Background()); err != nil {
		t.Fatalf("Ready with CPU up: %v", err)
	}
	if !f.gpuDown.Load() {
		t.Error("GPU should be marked down after a failed Ready")
	}
}

func TestFailoverProbeLoopRecoversGPU(t *testing.T) {
	var gpuUp atomic.Bool
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !gpuUp.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/info" {
			infoOK(w, "gpu")
			return
		}
		rerankOK(w, []int{0})
	}))
	defer gpu.Close()
	cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "cpu")
			return
		}
		rerankOK(w, []int{0})
	}))
	defer cpu.Close()

	f := NewFailover(FailoverOptions{
		GPU:          newTestClient(t, gpu, 0),
		CPU:          newTestClient(t, cpu, 0),
		ProbeEvery:   20 * time.Millisecond,
		ProbeTimeout: 200 * time.Millisecond,
	})
	if _, backend, err := f.Rank(context.Background(), "q", []string{"a"}); err != nil || backend != BackendCPU {
		t.Fatalf("down Rank: backend=%s err=%v", backend, err)
	}

	// A manual, unbuffered ticker: a send returns only once ProbeLoop has
	// taken the tick, so the second send proves the first probe finished.
	tick := make(chan time.Time)
	f.newTicker = func(time.Duration) (<-chan time.Time, func()) { return tick, func() {} }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.ProbeLoop(ctx)
		close(done)
	}()

	gpuUp.Store(true)
	tick <- time.Time{}
	tick <- time.Time{}
	cancel()
	<-done
	if f.gpuDown.Load() {
		t.Fatal("ProbeLoop did not clear GPU-down flag after recovery")
	}
	if _, backend, err := f.Rank(context.Background(), "q", []string{"a"}); err != nil || backend != BackendGPU {
		t.Fatalf("after probe: backend=%s err=%v", backend, err)
	}
}

// fakeClock is a manually advanced clock for Failover.now.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// cpuServer answers every rerank with the identity order.
func cpuServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "cpu")
			return
		}
		var req struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		order := make([]int, len(req.Texts))
		for i := range order {
			order[i] = i
		}
		rerankOK(w, order)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFailoverMarksGPUDownOnlyOnBackendFailure(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		wantDown bool
	}{
		{name: "5xx marks down", status: http.StatusInternalServerError, wantDown: true},
		{name: "503 marks down", status: http.StatusServiceUnavailable, wantDown: true},
		{name: "422 keeps GPU", status: http.StatusUnprocessableEntity, wantDown: false},
		{name: "400 keeps GPU", status: http.StatusBadRequest, wantDown: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/info" {
					infoOK(w, "gpu")
					return
				}
				http.Error(w, "nope", tt.status)
			}))
			defer gpu.Close()

			f := NewFailover(FailoverOptions{
				GPU:        newTestClient(t, gpu, 0),
				CPU:        newTestClient(t, cpuServer(t), 0),
				ProbeEvery: time.Hour,
			})
			_, backend, err := f.Rank(context.Background(), "q", []string{"a"})
			if err != nil || backend != BackendCPU {
				t.Fatalf("Rank: backend=%s err=%v, want cpu fallback", backend, err)
			}
			if got := f.gpuDown.Load(); got != tt.wantDown {
				t.Errorf("gpuDown = %v, want %v", got, tt.wantDown)
			}
		})
	}
}

func TestFailoverCallerCancelKeepsGPU(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "gpu")
			return
		}
		// The caller gives up while the GPU is still working on it.
		cancel()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer gpu.Close()
	defer close(release)

	f := NewFailover(FailoverOptions{
		GPU:        newTestClient(t, gpu, 0),
		CPU:        newTestClient(t, cpuServer(t), 0),
		ProbeEvery: time.Hour,
	})
	_, backend, err := f.Rank(ctx, "q", []string{"a"})
	if err == nil || backend != BackendNone {
		t.Fatalf("Rank with cancelled caller: backend=%s err=%v, want none + error", backend, err)
	}
	if f.gpuDown.Load() {
		t.Error("caller cancellation must not mark the GPU down")
	}
}

func TestFailoverOwnTimeoutMarksGPUDown(t *testing.T) {
	release := make(chan struct{})
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			infoOK(w, "gpu")
			return
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer gpu.Close()
	defer close(release)

	f := NewFailover(FailoverOptions{
		GPU:        newTestClient(t, gpu, 50*time.Millisecond),
		CPU:        newTestClient(t, cpuServer(t), 0),
		ProbeEvery: time.Hour,
	})
	_, backend, err := f.Rank(context.Background(), "q", []string{"a"})
	if err != nil || backend != BackendCPU {
		t.Fatalf("Rank: backend=%s err=%v, want cpu fallback", backend, err)
	}
	if !f.gpuDown.Load() {
		t.Error("GPU exceeding its own budget must be marked down")
	}
}

func TestIsBackendFailure(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"transport", errTransport{err: errors.New("connection refused")}, true},
		{"5xx", errServer{status: 502}, true},
		{"wrapped 5xx", fmt.Errorf("batch: %w", errServer{status: 500}), true},
		{"own budget", errBudgetExceeded{err: context.DeadlineExceeded}, true},
		{"4xx", errors.New("rerank returned 422: bad"), false},
		{"413", errPayloadTooLarge{status: 413}, false},
		{"caller cancel", fmt.Errorf("cancelled: %w", context.Canceled), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsBackendFailure(tt.err); got != tt.want {
				t.Errorf("IsBackendFailure(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestFailoverSingleProbeWhenCooldownEnds(t *testing.T) {
	var probes atomic.Int32
	release := make(chan struct{})
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			probes.Add(1)
			// Hold the probe so concurrent callers overlap with it.
			<-release
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer gpu.Close()

	clock := newFakeClock()
	f := NewFailover(FailoverOptions{
		GPU:          newTestClient(t, gpu, 0),
		CPU:          newTestClient(t, cpuServer(t), 0),
		ProbeEvery:   time.Second,
		ProbeTimeout: 5 * time.Second,
	})
	f.now = clock.Now
	f.markGPUDown()
	clock.Advance(2 * time.Second)

	const callers = 8
	var wg sync.WaitGroup
	results := make(chan string, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, backend, _ := f.Rank(context.Background(), "q", []string{"a"})
			results <- backend
		}()
	}
	// callers-1 losers finish on CPU without probing; then free the winner.
	for range callers - 1 {
		if b := <-results; b != BackendCPU {
			t.Errorf("backend = %q, want cpu", b)
		}
	}
	close(release)
	wg.Wait()
	if b := <-results; b != BackendCPU {
		t.Errorf("prober backend = %q, want cpu", b)
	}
	if got := probes.Load(); got != 1 {
		t.Errorf("GET /info probes = %d, want exactly 1", got)
	}
}
