package indexer

import (
	"context"
	"log/slog"
	"time"

	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// RunHeadingMetricsUpdater publishes per-repo heading-index gauges every minute.
// One pass on entry so dashboards aren't blank for the first 60 seconds.
// Mirrors runEmbeddingCacheGC's ctx handling: returns on ctx.Done(), no
// WaitGroup membership (read-only metric reads, safe to abandon on shutdown).
func RunHeadingMetricsUpdater(ctx context.Context, st store.VectorStore, repos func() []RepoConfig) {
	const interval = 1 * time.Minute

	update := func() {
		for _, r := range repos() {
			statCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			stats, err := st.HeadingIndexStats(statCtx, r.Name)
			cancel()
			if err != nil {
				slog.Warn("heading metrics: HeadingIndexStats failed", "repo", r.Name, "error", err)
				continue
			}
			metrics.HeadingIndexRows.WithLabelValues(r.Name).Set(float64(stats.TotalRows))
			metrics.HeadingIndexFiles.WithLabelValues(r.Name).Set(float64(stats.DistinctFiles))
			metrics.HeadingIndexPending.WithLabelValues(r.Name).Set(float64(stats.Pending))
			metrics.HeadingEmbedExhausted.WithLabelValues(r.Name).Set(float64(stats.Exhausted))
			metrics.HeadingIndexLagSeconds.WithLabelValues(r.Name).Set(stats.OldestPendingAge.Seconds())
		}
	}
	update()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			update()
		}
	}
}
