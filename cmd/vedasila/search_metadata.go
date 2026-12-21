package main

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/sectionmeta"
	"github.com/vibak-mutant/vedasila/internal/store"
)

func chunkMetadata(c store.SearchResult) sectionmeta.Meta {
	if c.SectionMeta != nil {
		return *c.SectionMeta
	}
	return sectionmeta.Describe(c.Path, "")
}

func headingFacts(h store.HeadingResult) *sectionmeta.Meta { m := headingMetadata(h); return &m }
func headingMetadata(h store.HeadingResult) sectionmeta.Meta {
	if h.SectionMeta != nil {
		return *h.SectionMeta
	}
	return sectionmeta.Describe(h.Path, h.Title)
}

// Keep the original rank on ties. Displacement is bounded so a matching
// environment alone cannot pull an unrelated passage from the bottom.
func preferSections[T any](rows []T, intent sectionmeta.Intent, describe func(T) sectionmeta.Meta) []T {
	if !intent.Active() || len(rows) < 2 {
		return rows
	}
	type candidate struct {
		row  T
		rank int
	}
	candidates := make([]candidate, len(rows))
	today := time.Now().UTC().Format(time.DateOnly)
	for n, row := range rows {
		candidates[n] = candidate{row, n - intent.Signal(describe(row), today)}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].rank < candidates[j].rank })
	out := make([]T, len(rows))
	for i, c := range candidates {
		out[i] = c.row
	}
	return out
}

type snapshotStatus struct {
	Status            string     `json:"status"`
	LastSuccess       *time.Time `json:"last_success,omitempty"`
	LastChange        *time.Time `json:"last_change,omitempty"`
	StaleAfterSeconds int64      `json:"stale_after_seconds"`
}

func addSourceStatus(ctx context.Context, result *mcp.CallToolResult, st store.VectorStore, idx *indexer.Indexer, filter store.SearchFilter, requestedRepo string, results []fusionResult) {
	if idx == nil {
		return
	}
	wanted := map[string]bool{}
	for _, r := range results {
		wanted[r.Repo] = true
	}
	if requestedRepo != "" {
		wanted[requestedRepo] = true
	}
	// Status reads are best-effort. A blocked pool must not hold up an
	// otherwise successful retrieval until its entire MCP deadline expires.
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	sources := map[string]snapshotStatus{}
	var notes strings.Builder
	eligible := filter.SearchRepos()
	for _, repo := range idx.Repos() {
		if !slices.Contains(eligible, repo.Name) || !repo.UsesSnapshot() && !wanted[repo.Name] {
			continue
		}
		budget := min(repo.ParseInterval(), time.Duration(1<<63-1)/3) * 3
		state := snapshotStatus{Status: "unknown", StaleAfterSeconds: int64(budget.Seconds())}
		if reader, ok := st.(store.SourcePollReader); ok {
			poll, err := reader.ReadSourcePoll(ctx, repo.Name)
			if err == nil && !poll.LastSuccess.IsZero() {
				state.LastSuccess = &poll.LastSuccess
				if !poll.LastChange.IsZero() {
					state.LastChange = &poll.LastChange
				}
				age := time.Since(poll.LastSuccess)
				switch {
				case age > budget:
					state.Status = "stale"
				case age >= 0:
					state.Status = "fresh"
				}
			}
		}
		if repo.UsesSnapshot() && state.Status != "fresh" {
			fmt.Fprintf(&notes, "%s snapshot %s: %s", repo.SnapshotName(), repo.Name, state.Status)
			if state.LastSuccess != nil {
				fmt.Fprintf(&notes, " (last successful poll %s)", state.LastSuccess.UTC().Format(time.RFC3339))
			}
			notes.WriteString(".\n")
		}
		sources[repo.Name] = state
	}
	if len(sources) == 0 {
		return
	}
	meta, ok := result.StructuredContent.(map[string]any)
	if !ok {
		meta = map[string]any{}
		result.StructuredContent = meta
	}
	meta["source_status"] = sources
	if notes.Len() > 0 {
		result.Content[0] = mcp.NewTextContent(notes.String() + "\n" + result.Content[0].(mcp.TextContent).Text)
	}
}
