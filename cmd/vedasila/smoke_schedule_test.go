package main

import (
	"testing"
	"time"
)

func TestSmokeSchedule(t *testing.T) {
	for _, tc := range []struct {
		offset    int
		now, want string
	}{
		{2, "2026-12-11T10:01:59Z", "2026-12-11T10:02:00Z"},
		{4, "2026-12-11T10:02:01Z", "2026-12-11T10:04:00Z"},
		{2, "2026-12-11T10:02:00Z", "2026-12-11T10:32:00Z"},
		{4, "2026-12-11T23:34:00Z", "2026-12-12T00:04:00Z"},
	} {
		now, err := time.Parse(time.RFC3339, tc.now)
		if err != nil {
			t.Fatal(err)
		}
		if got := nextSmoke(now, tc.offset).Format(time.RFC3339); got != tc.want {
			t.Errorf("next %d: %s, want %s", tc.offset, got, tc.want)
		}
	}
}
func TestSmokeResultScope(t *testing.T) {
	const header = "Repo: handbook | File: **docs/index.md**"
	const good = header + "\n---\nText: sample\n---\n\n"
	const other = "Repo: catalog | File: **file.md**\n---\nText: sample\n---\n\n"
	for _, bad := range []string{other + good, good + other, "Repo: handbook | File: **other.md**\n---\nText: x\n" + header + "\n---\n", ""} {
		if checkSmokeResult(bad, nil, extendedSmokeProfile(t).Canaries[0]) == nil {
			t.Error("unexpected result accepted")
		}
	}
	if err := checkSmokeResult(good+good, nil, extendedSmokeProfile(t).Canaries[0]); err != nil {
		t.Fatal(err)
	}
}

func TestSmokeMatchesCanonicalPathAndDisplayedFilename(t *testing.T) {
	canary := smokeCanary{Repo: "handbook", Path: "docs/index.md"}
	const text = "Repo: handbook | File: **index.md**\n---\nText: sample\n---\n\n"
	row := map[string]string{"repo": canary.Repo, "filename": "index.md", "path": canary.Path}
	response := map[string]any{"results": []any{row}}
	assertSmokeError(t, checkSmokeResult(text, response, canary), "")
	assertSmokeError(t, checkSmokeResult(text+text, response, canary), "malformed structured search results")
	row["path"] = "other/docs/index.md"
	assertSmokeError(t, checkSmokeResult(text, response, canary), "expected search result missing")
	row["path"] = canary.Path
	row["repo"] = "other"
	assertSmokeError(t, checkSmokeResult(text, response, canary), "inconsistent search result paths")
	row["repo"] = canary.Repo
	row["filename"] = "wrong.md"
	assertSmokeError(t, checkSmokeResult(text, response, canary), "inconsistent search result paths")
	delete(row, "filename")
	assertSmokeError(t, checkSmokeResult(text, response, canary), "inconsistent search result paths")
	const legacy = "Repo: handbook | File: **docs/index.md**\n---\nText: sample\n---\n\n"
	assertSmokeError(t, checkSmokeResult(legacy, response, canary), "")
}
