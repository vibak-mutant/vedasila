package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestSourceSnapshotAtomicScrape(t *testing.T) {
	collector := newSourceSnapshotCollector()
	registry := prometheus.NewRegistry()
	registry.MustRegister(collector)
	collector.Confirm("repo", collector.Revision("repo"), time.Unix(300, 0), time.Unix(200, 0), 10)

	// Block the first scrape between samples while another confirmation is
	// published. Samples written by the scrape afterwards must be immutable.
	scrape := make(chan prometheus.Metric)
	go func() {
		defer close(scrape)
		collector.Collect(scrape)
	}()
	first := <-scrape
	collector.Confirm("repo", collector.Revision("repo"), time.Unix(450, 0), time.Time{}, 20)
	collector.Confirm("repo", collector.Revision("repo"), time.Unix(350, 0), time.Unix(350, 0), 15)
	samples := []prometheus.Metric{first}
	for sample := range scrape {
		samples = append(samples, sample)
	}
	want := map[*prometheus.Desc]float64{collector.lastSuccess: 300, collector.lastChange: 200, collector.documents: 10}
	if len(samples) != len(want) {
		t.Fatalf("first scrape collected %d samples", len(samples))
	}
	for _, sample := range samples {
		var value dto.Metric
		if err := sample.Write(&value); err != nil {
			t.Fatal(err)
		}
		if expected, ok := want[sample.Desc()]; !ok || value.GetGauge().GetValue() != expected {
			t.Fatalf("mixed confirmation in first scrape: %v %v", sample.Desc(), value.GetGauge())
		}
	}

	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]float64{
		"mcp_kb_source_last_success_timestamp_seconds": 450,
		"mcp_kb_source_last_change_timestamp_seconds":  0,
		"mcp_kb_source_corpus_documents":               20,
	}
	if len(families) != len(expected) {
		t.Fatalf("second scrape collected %d metric families", len(families))
	}
	for _, family := range families {
		if value, ok := expected[family.GetName()]; !ok || len(family.Metric) != 1 || family.Metric[0].GetGauge().GetValue() != value {
			t.Fatalf("second scrape did not report the new baseline: %v", family)
		}
	}
}

func TestSourceSnapshotOrdersReadAndConfirmation(t *testing.T) {
	collector := newSourceSnapshotCollector()
	registry := prometheus.NewRegistry()
	registry.MustRegister(collector)
	read := collector.Revision("repo")
	first := time.Unix(100, 0)
	collector.Confirm("repo", read, first, first, 7)
	// An empty lookup began before the first confirmation was published.
	collector.Restore("repo", read, time.Time{}, time.Time{}, 0)
	check := func(want map[string]float64) {
		t.Helper()
		got, err := registry.Gather()
		if err != nil || len(got) != len(want) {
			t.Fatalf("got %v, err %v, want %v", got, err, want)
		}
		for _, family := range got {
			if value, ok := want[family.GetName()]; !ok || family.Metric[0].GetGauge().GetValue() != value {
				t.Fatalf("wrong sample %v, want %v", family, want)
			}
		}
	}
	check(map[string]float64{
		"mcp_kb_source_last_success_timestamp_seconds": 100,
		"mcp_kb_source_last_change_timestamp_seconds":  100,
		"mcp_kb_source_corpus_documents":               7,
	})
	oldWrite := collector.Revision("repo")
	collector.Restore("repo", oldWrite, time.Time{}, time.Time{}, 0)
	collector.Confirm("repo", oldWrite, time.Unix(200, 0), first, 10)
	collector.Restore("repo", oldWrite, first, first, 7)
	check(map[string]float64{
		"mcp_kb_source_last_success_timestamp_seconds": 0,
		"mcp_kb_source_last_change_timestamp_seconds":  0,
	})
}

func TestSourceSnapshotRepeatedEmptyReadIsBarrier(t *testing.T) {
	collector := newSourceSnapshotCollector()
	const repo = "repo"
	empty := time.Time{}
	collector.Restore(repo, collector.Revision(repo), empty, empty, 0)
	beforeReset := collector.Revision(repo)
	if !collector.Restore(repo, beforeReset, empty, empty, 0) {
		t.Fatal("the empty history read did not publish")
	}
	if collector.Restore(repo, beforeReset, empty, empty, 0) {
		t.Fatal("a parallel read accepted a stale revision")
	}
	if !collector.Restore(repo, collector.Revision(repo), empty, empty, 0) {
		t.Fatal("retrying the parallel read did not converge")
	}
	first := time.Unix(100, 0)
	if collector.Confirm(repo, beforeReset, first, empty, 1) {
		t.Fatal("late confirmation crossed the empty history barrier")
	}
	fresh := collector.Revision(repo)
	if !collector.Confirm(repo, fresh, first, empty, 1) {
		t.Fatal("the new confirmation did not publish")
	}
	if collector.Restore(repo, fresh, empty, empty, 0) {
		t.Fatal("an empty read that began before publication erased a newer confirmation")
	}
	confirmed := collector.Revision(repo)
	if !collector.Restore(repo, confirmed, first, empty, 1) || collector.Revision(repo) != confirmed {
		t.Fatal("rereading the same nonempty history changed the revision")
	}
}
