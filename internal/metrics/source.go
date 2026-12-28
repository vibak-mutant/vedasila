package metrics

import (
	"maps"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// @metric description Unix timestamp in seconds of the latest fully successful source poll, or zero when shared storage confirms there is no history.
	// @metric calculation Stored after every successful poll including an unchanged corpus; absent until shared history is read or a poll confirms it.
	// @label repo Source name from the configured REPOS_CONFIG list.
	sourceLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mcp_kb_source_last_success_timestamp_seconds",
		Help: "Unix timestamp of the last successful source poll; zero when storage confirms there is no history.",
	}, []string{"repo"})

	// @metric description Unix timestamp in seconds when a successful poll last confirmed changed source content, or zero when there is no recorded change.
	// @metric calculation Set after a successful poll when the source fingerprint differs from the previous confirmed fingerprint; absent before the shared state is known.
	// @label repo Source name from the configured REPOS_CONFIG list.
	sourceLastChange = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mcp_kb_source_last_change_timestamp_seconds",
		Help: "Unix timestamp of the last confirmed source content change; zero when change history is unknown.",
	}, []string{"repo"})

	// @metric description Failed source poll attempts on this process, including failures in lock acquisition, embedding or status writes.
	// @metric calculation Incremented once per known failed attempt, excluding lock contention skips, cancellation before confirmation and indeterminate commit outcomes.
	// @label repo Source name from the configured REPOS_CONFIG list.
	SourcePollErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mcp_kb_source_poll_errors_total",
		Help: "Failed source poll attempts on this process.",
	}, []string{"repo"})

	// @metric description End-to-end source poll attempt duration in seconds on this process.
	// @metric calculation Observed after a known outcome including lock acquisition, source fetch, index work and confirmation; excludes skips, cancellation before confirmation and indeterminate attempts.
	// @label repo Source name from the configured REPOS_CONFIG list.
	// @label status Result of the attempt: success or error.
	SourcePollDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mcp_kb_source_poll_duration_seconds",
		Help:    "Duration of completed source poll attempts in seconds by outcome.",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 900, 1800, 3600},
	}, []string{"repo", "status"})

	// @metric description Documents in the last confirmed source corpus, including eligible Git files without searchable chunks.
	// @metric calculation Set to the distinct eligible Git path count or rendered Atlas document count after a fully successful poll; absent before the first success.
	// @label repo Source name from the configured REPOS_CONFIG list.
	sourceCorpusDocuments = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mcp_kb_source_corpus_documents",
		Help: "Documents in the last confirmed source corpus; absent before the first success.",
	}, []string{"repo"})

	// @metric description Selected files over the size limit which source polls on this process left out of the index.
	// @metric calculation Incremented once per such file in every poll that finds it, after rows of its earlier version are removed; does not make the poll fail.
	// @label repo Source name from the configured REPOS_CONFIG list.
	SourceOversizedFiles = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mcp_kb_source_oversized_files_total",
		Help: "Files over the size limit left out of the index, counted in every source poll on this process.",
	}, []string{"repo"})

	// @metric description Failures while extracting or updating the structural heading index for a source on this process.
	// @metric calculation Incremented on heading parser failure or a heading-specific index write failure, including during a structural refresh.
	// @label repo Source name from the configured REPOS_CONFIG list.
	// @label stage Heading operation that failed: parse or publish.
	SourceHeadingErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mcp_kb_source_heading_errors_total",
		Help: "Heading structure extraction and publication failures by operation.",
	}, []string{"repo", "stage"})
)

// SourceSnapshots exports the three gauges of each confirmed source snapshot.
var SourceSnapshots = newSourceSnapshotCollector()

func init() {
	prometheus.MustRegister(SourceSnapshots)
}

type sourceSnapshot struct {
	lastSuccess time.Time
	lastChange  time.Time
	documents   int
	revision    uint64
	resetAt     uint64
}

type sourceSnapshotCollector struct {
	mu        sync.RWMutex
	snapshots map[string]sourceSnapshot

	lastSuccess, lastChange, documents *prometheus.Desc
}

func newSourceSnapshotCollector() *sourceSnapshotCollector {
	return &sourceSnapshotCollector{
		snapshots:   make(map[string]sourceSnapshot),
		lastSuccess: gaugeDescriptor(sourceLastSuccess),
		lastChange:  gaugeDescriptor(sourceLastChange),
		documents:   gaugeDescriptor(sourceCorpusDocuments),
	}
}

// The unregistered GaugeVec declarations provide descriptors and static
// metadata. This collector emits const samples instead of live gauges.
func gaugeDescriptor(gauge *prometheus.GaugeVec) *prometheus.Desc {
	ch := make(chan *prometheus.Desc, 1)
	gauge.Describe(ch)
	return <-ch
}

// Revision is captured before reading or confirming the shared state.
func (c *sourceSnapshotCollector) Revision(repo string) uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshots[repo].revision
}

// Restore publishes an authoritative storage read, including known empty
// history. It returns false when a concurrent publication requires a new read.
func (c *sourceSnapshotCollector) Restore(repo string, since uint64, lastSuccess, lastChange time.Time, documents int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	previous := c.snapshots[repo]
	if previous.revision != since {
		return false
	}
	// Even repeated empty reads can follow a reset that discarded a commit
	// whose successful response has not yet reached this collector.
	emptyHistory := lastSuccess.IsZero()
	if !emptyHistory && lastSuccess.Equal(previous.lastSuccess) && lastChange.Equal(previous.lastChange) && documents == previous.documents {
		return true
	}
	next := sourceSnapshot{lastSuccess: lastSuccess, lastChange: lastChange, documents: documents, revision: previous.revision + 1, resetAt: previous.resetAt}
	if emptyHistory || lastSuccess.Before(previous.lastSuccess) {
		next.resetAt = next.revision
	}
	c.snapshots[repo] = next
	return true
}

// Confirm publishes a completed poll unless a newer snapshot is already known.
// It returns false if an empty or older history was read during confirmation
// and a fresh read is required to distinguish old history from the new baseline.
func (c *sourceSnapshotCollector) Confirm(repo string, since uint64, lastSuccess, lastChange time.Time, documents int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	previous := c.snapshots[repo]
	if since < previous.resetAt {
		return false
	}
	if lastSuccess.After(previous.lastSuccess) {
		c.snapshots[repo] = sourceSnapshot{lastSuccess: lastSuccess, lastChange: lastChange, documents: documents, revision: previous.revision + 1, resetAt: previous.resetAt}
	}
	return true
}

func (c *sourceSnapshotCollector) Delete(repo string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.snapshots, repo)
}

func (c *sourceSnapshotCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.lastSuccess
	ch <- c.lastChange
	ch <- c.documents
}

func (c *sourceSnapshotCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	snapshots := maps.Clone(c.snapshots)
	c.mu.RUnlock()
	for repo, state := range snapshots {
		ch <- prometheus.MustNewConstMetric(c.lastSuccess, prometheus.GaugeValue, unixSeconds(state.lastSuccess), repo)
		ch <- prometheus.MustNewConstMetric(c.lastChange, prometheus.GaugeValue, unixSeconds(state.lastChange), repo)
		if !state.lastSuccess.IsZero() {
			ch <- prometheus.MustNewConstMetric(c.documents, prometheus.GaugeValue, float64(state.documents), repo)
		}
	}
}

func unixSeconds(timestamp time.Time) float64 {
	if timestamp.IsZero() {
		return 0
	}
	return float64(timestamp.UnixMicro()) / 1e6
}
