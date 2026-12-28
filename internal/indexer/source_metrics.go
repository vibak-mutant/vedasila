package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/store"
)

type sourceSnapshot struct {
	fingerprint string
	documents   int
}

func gitSourceSnapshot(files map[string]string) sourceSnapshot {
	hash := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(files)) {
		blob := files[path]
		// Prefix lengths keep distinct path/blob pairs unambiguous.
		fmt.Fprintf(hash, "%d:%s%d:%s", len(path), path, len(blob), blob)
	}
	// The prefix is stored in source_poll_state and dates from the former API
	// source. Changing it would report every source as changed after an upgrade.
	return sourceSnapshot{fingerprint: "gitlab:" + hex.EncodeToString(hash.Sum(nil)), documents: len(files)}
}

func (idx *Indexer) observeSourcePoll(ctx context.Context, repo string, start time.Time, result *Result, record store.SourcePollRecorder) {
	// A queued or contended pass did not check the source. Caller shutdown
	// also gives no evidence of a source failure.
	if result.Locked {
		return
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if result.Err == nil {
			result.Err = ctxErr
			result.Message = "source poll did not complete: " + safeFailureReason(ctxErr)
		}
		if errors.Is(ctxErr, context.Canceled) {
			return
		}
	}
	if _, configured := idx.FindRepo(repo); !configured {
		return
	}
	var writeFailure string
	if record != nil && result.Err == nil {
		version := metrics.SourceSnapshots.Revision(repo)
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		state, err := record(writeCtx, result.source.fingerprint, result.source.documents)
		cancel()
		switch {
		case err == nil:
			if !metrics.SourceSnapshots.Confirm(repo, version, state.LastSuccess, state.LastChange, state.Documents) {
				if st, ok := idx.store.(store.SourcePollReader); ok {
					readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
					readSourceMetric(readCtx, st, repo)
					cancel()
				}
			}
		case errors.Is(err, store.ErrSourcePollOutcomeUnknown):
			result.Err = store.ErrSourcePollOutcomeUnknown
			result.Message = result.Err.Error()
			slog.Warn(result.Message, "repo", repo)
			return // do not count it as either a known success or a known error
		case errors.Is(ctx.Err(), context.Canceled):
			result.Err = context.Canceled
			result.Message = "source poll did not complete: cancelled"
			return
		default:
			// This result reaches HTTP and MCP callers. Store errors can contain
			// query parameters, credential material, or response bodies.
			writeFailure = safeFailureReason(err)
			result.Message = "source poll status write failed: " + writeFailure
			result.Err = errors.New(result.Message)
		}
	}
	status := "success"
	if result.Err != nil {
		status = "error"
		metrics.SourcePollErrors.WithLabelValues(repo).Inc()
		if writeFailure != "" {
			slog.Warn("source poll status write failed", "repo", repo, "reason", writeFailure)
		} else {
			slog.Warn("source poll failed", "repo", repo, "reason", safeFailureReason(result.Err))
		}
	}
	metrics.SourcePollDuration.WithLabelValues(repo, status).Observe(time.Since(start).Seconds())
}

func observeHeadingPublicationFailure(repo string, err error) {
	if errors.Is(err, store.ErrHeadingPublication) {
		metrics.SourceHeadingErrors.WithLabelValues(repo, "publish").Inc()
	}
}

func (idx *Indexer) initializeSourceMetrics() {
	for _, repo := range idx.list() {
		initializeMetrics(repo.Name)
	}
}

func initializeMetrics(repo string) {
	metrics.SourcePollErrors.WithLabelValues(repo)
	metrics.SourceOversizedFiles.WithLabelValues(repo)
	metrics.SourcePollDuration.WithLabelValues(repo, "success")
	metrics.SourcePollDuration.WithLabelValues(repo, "error")
	metrics.SourceHeadingErrors.WithLabelValues(repo, "parse")
	metrics.SourceHeadingErrors.WithLabelValues(repo, "publish")
}

func (idx *Indexer) refreshSourceMetrics(ctx context.Context) {
	st, ok := idx.store.(store.SourcePollReader)
	if !ok {
		return
	}
	for _, repo := range idx.list() {
		if ctx.Err() != nil {
			return
		}
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		readSourceMetric(readCtx, st, repo.Name)
		cancel()
	}
}

func readSourceMetric(ctx context.Context, st store.SourcePollReader, repo string) {
	for {
		version := metrics.SourceSnapshots.Revision(repo)
		state, err := st.ReadSourcePoll(ctx, repo)
		if err != nil {
			slog.Warn("source poll status read failed", "repo", repo, "reason", safeFailureReason(err))
			return
		}
		if metrics.SourceSnapshots.Restore(repo, version, state.LastSuccess, state.LastChange, state.Documents) || ctx.Err() != nil {
			return
		}
	}
}

func (idx *Indexer) runSourceMetricsUpdater(ctx context.Context) {
	idx.refreshSourceMetrics(ctx)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			idx.refreshSourceMetrics(ctx)
		}
	}
}
