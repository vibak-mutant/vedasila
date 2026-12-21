package reranker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
)

// Backend names the rerank service that produced a ranking, or none if both
// failed. These strings are Prometheus label values — keep them stable.
const (
	BackendGPU  = "gpu"
	BackendCPU  = "cpu"
	BackendNone = "none"
)

const (
	defaultProbeEvery   = 10 * time.Second
	defaultProbeTimeout = time.Second
	// Bound the fallback candidate pool to keep CPU reranking within the
	// request's time budget. Operators can adjust it for their backend.
	defaultCPUMax = 16
)

// FailoverOptions configures Failover.
type FailoverOptions struct {
	GPU          *Client       // preferred backend; nil = GPU not configured
	CPU          *Client       // fallback; nil = no CPU standby
	CPUMax       int           // candidates sent to CPU; 0 = defaultCPUMax
	ProbeEvery   time.Duration // how long GPU stays skipped after a failure, default 10s
	ProbeTimeout time.Duration // budget for GET /info while GPU is marked down, default 1s
}

// Failover prefers the GPU reranker and falls back to a CPU one.
//
// A failed GPU Rank marks the GPU down: subsequent calls skip it until
// ProbeEvery elapses, then a cheap Ready probe (not a full Rank) decides
// whether to return to GPU. Recovery needs no process restart.
//
// Rank never shares one deadline across both backends — a GPU timeout must
// not leave the CPU call with a already-expired context.
type Failover struct {
	gpu          *Client
	cpu          *Client
	cpuMax       int
	probeEvery   time.Duration
	probeTimeout time.Duration
	gpuDown      atomic.Bool
	nextProbe    atomic.Int64 // unix nano; 0 = probe immediately

	// now and newTicker are the clock; tests replace them to avoid sleeping.
	now       func() time.Time
	newTicker func(time.Duration) (<-chan time.Time, func())
}

func realTicker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// NewFailover builds a Failover. At least one of GPU or CPU must be set.
func NewFailover(opts FailoverOptions) *Failover {
	probeEvery := opts.ProbeEvery
	if probeEvery <= 0 {
		probeEvery = defaultProbeEvery
	}
	probeTimeout := opts.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = defaultProbeTimeout
	}
	cpuMax := opts.CPUMax
	if cpuMax <= 0 {
		cpuMax = defaultCPUMax
	}
	return &Failover{
		gpu:          opts.GPU,
		cpu:          opts.CPU,
		cpuMax:       cpuMax,
		probeEvery:   probeEvery,
		probeTimeout: probeTimeout,
		now:          time.Now,
		newTicker:    realTicker,
	}
}

// Configured reports whether any backend is present.
func (f *Failover) Configured() bool {
	return f != nil && (f.gpu != nil || f.cpu != nil)
}

// Rank scores texts, preferring GPU. backend is gpu, cpu, or none.
// An error is returned only when no backend produced a ranking; the caller
// is expected to drop the rerank leg and continue the search.
//
// With backend == cpu the result is shorter than texts: the CPU reranker only
// scores texts[:CPUMax], so every returned Index is below CPUMax and the
// remaining candidates are absent. The caller must keep them in its own order.
//
// Only failures that say something about the GPU's health (IsBackendFailure:
// transport error, 5xx, the client's own timeout) mark it down. A cancelled
// caller or a 4xx caused by this particular request leaves the GPU in service.
func (f *Failover) Rank(ctx context.Context, query string, texts []string) ([]RankedIndex, string, error) {
	return f.RankWithGuard(ctx, query, texts, nil)
}

// RankWithGuard checks maySend before each POST, including retries, batches,
// and fallback. A revoked candidate aborts ranking without changing backend health.
func (f *Failover) RankWithGuard(ctx context.Context, query string, texts []string, maySend func() bool) ([]RankedIndex, string, error) {
	if len(texts) == 0 {
		return []RankedIndex{}, BackendNone, nil
	}
	if !f.Configured() {
		return nil, BackendNone, fmt.Errorf("reranker: no backend configured")
	}

	if f.shouldTryGPU(ctx) {
		ranked, err := f.gpu.rank(ctx, query, texts, maySend)
		if err == nil {
			f.markGPUUp()
			return ranked, BackendGPU, nil
		}
		if errors.Is(err, ErrCandidateRevoked) || ctx.Err() != nil {
			return nil, BackendNone, err
		}
		if IsBackendFailure(err) {
			f.markGPUDown()
		}
	}

	if f.cpu != nil {
		cpuTexts := texts
		if f.cpuMax > 0 && len(cpuTexts) > f.cpuMax {
			cpuTexts = cpuTexts[:f.cpuMax]
		}
		ranked, err := f.cpu.rank(ctx, query, cpuTexts, maySend)
		if err == nil {
			return ranked, BackendCPU, nil
		}
		return nil, BackendNone, err
	}
	return nil, BackendNone, fmt.Errorf("reranker: GPU unavailable and no CPU fallback")
}

// Ready reports whether at least one backend answers GET /info.
// GPU success clears the down flag; GPU failure marks it down so Rank
// will skip straight to CPU until the next probe.
func (f *Failover) Ready(ctx context.Context) error {
	if !f.Configured() {
		return fmt.Errorf("reranker: no backend configured")
	}
	var gpuErr, cpuErr error
	if f.gpu != nil {
		gpuErr = f.gpu.Ready(ctx)
		if gpuErr == nil {
			f.markGPUUp()
			return nil
		}
		// A probe aborted by the caller says nothing about the GPU.
		if ctx.Err() == nil {
			f.markGPUDown()
		}
	}
	if f.cpu != nil {
		cpuErr = f.cpu.Ready(ctx)
		if cpuErr == nil {
			return nil
		}
	}
	return errors.Join(gpuErr, cpuErr)
}

// ProbeLoop periodically Ready-probes a down GPU so Rank can return to it
// without waiting for the next search. Stops when ctx is cancelled.
func (f *Failover) ProbeLoop(ctx context.Context) {
	if f == nil || f.gpu == nil {
		return
	}
	tick, stop := f.newTicker(f.probeEvery)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			if !f.gpuDown.Load() {
				continue
			}
			pctx, cancel := context.WithTimeout(ctx, f.probeTimeout)
			err := f.gpu.Ready(pctx)
			cancel()
			if err == nil {
				f.markGPUUp()
			}
		}
	}
}

func (f *Failover) shouldTryGPU(ctx context.Context) bool {
	if f.gpu == nil {
		return false
	}
	if !f.gpuDown.Load() {
		return true
	}
	next := f.nextProbe.Load()
	now := f.now()
	if now.UnixNano() < next {
		return false
	}
	// Only the caller that moves nextProbe forward probes; concurrent
	// callers that lost the race go straight to CPU instead of piling
	// probes onto a GPU that is probably still dead.
	if !f.nextProbe.CompareAndSwap(next, now.Add(f.probeEvery).UnixNano()) {
		return false
	}
	// Cheap GET /info instead of a full Rank: if GPU is still dead we
	// must not spend the Rank timeout before going to CPU.
	pctx, cancel := context.WithTimeout(ctx, f.probeTimeout)
	err := f.gpu.Ready(pctx)
	cancel()
	if err == nil {
		f.markGPUUp()
		return true
	}
	if ctx.Err() == nil {
		f.markGPUDown()
	}
	return false
}

func (f *Failover) markGPUDown() {
	if f.gpuDown.CompareAndSwap(false, true) {
		slog.Warn("rerank: GPU backend down, using CPU fallback")
	}
	f.nextProbe.Store(f.now().Add(f.probeEvery).UnixNano())
}

func (f *Failover) markGPUUp() {
	if f.gpuDown.CompareAndSwap(true, false) {
		slog.Info("rerank: GPU backend recovered")
	}
	f.nextProbe.Store(0)
}
