package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestDualHandler_FormatsByLevelAndMasksSecrets(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(NewDualHandler(&buf, slog.LevelInfo)).With("service", "vedasila")

	log.Info("indexed", "repo", "kb", "GITLAB_TOKEN", "glpat-x")
	line := buf.String()
	if !strings.Contains(line, "level=INFO") || !strings.Contains(line, "repo=kb") {
		t.Errorf("info line is not logfmt: %q", line)
	}
	if strings.Contains(line, "glpat-x") || !strings.Contains(line, "GITLAB_TOKEN=***") {
		t.Errorf("token not masked: %q", line)
	}

	buf.Reset()
	log.Error("commit failed", "path", "a.md", "apiKey", "k")
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("error line is not JSON: %q (%v)", buf.String(), err)
	}
	if rec["level"] != "ERROR" || rec["service"] != "vedasila" || rec["apiKey"] != "***" || rec["source"] == nil {
		t.Errorf("unexpected error record: %v", rec)
	}

	buf.Reset()
	log.Debug("hidden")
	if buf.Len() != 0 {
		t.Errorf("debug must be filtered at info level, got %q", buf.String())
	}
}
