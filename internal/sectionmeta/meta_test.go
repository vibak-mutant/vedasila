package sectionmeta

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidityAndObservation(t *testing.T) {
	base := Describe("docs/runbooks/a.md", "Prod, check 2025-07-01")
	if base.ObservedOn != "" || base.SectionDate != "2025-07-01" || base.ValidFrom != "" {
		t.Fatal(base)
	}
	for _, declaration := range []string{
		"<!-- kb-section kind=historical valid_from=2025-02-30 -->",
		"<!-- kb-section valid_until=2026-01-01 valid_from=2026-01-01 -->",
		"<!-- kb-section environment=test environment=prod -->",
	} {
		if got := ApplyDeclaration(base, declaration); got != base {
			t.Fatal(got)
		}
	}
	m := ApplyDeclaration(base, "<!-- kb-section kind=historical valid_from=2025-01-01 valid_until=2026-01-01 -->")
	for date, want := range map[string]int{"2024-12-31": -20, "2025-01-01": -2, "2025-07-01": 14, "2026-01-01": -12} {
		if got := (Intent{AsOf: date}).Signal(m, ""); got != want {
			t.Errorf("%s: got %d want %d", date, got, want)
		}
	}
	if v := Question("prod/test 2025-01-01 or 01.01.2026"); v.Active() {
		t.Fatal(v)
	}
}

func TestLanguageQueries(t *testing.T) {
	for query, want := range map[string]string{"Produktion heute": "prod", "Testumgebung jetzt": "test", "Production aujourd’hui": "prod", "Essais aujourd'hui": "test", "Producción hoy": "prod", "Pruebas ahora": "test", "Today’s production status": "prod", "Today\x27s production status": "prod", "Production today": "prod"} {
		if v := Question(query); !v.Current || v.Environment != want {
			t.Errorf("%s: %+v", query, v)
		}
	}
	for title, kind := range map[string]string{"Archiv": "historical", "Proposition": "proposal", "Experimento": "experiment"} {
		if m := Describe("guide.md", title); m.Kind != kind {
			t.Errorf("%s: %+v", title, m)
		}
	}
}

func TestUnrelatedTitles(t *testing.T) {
	for _, title := range []string{"Archivo de configuración", "Unarchived files", "Expérience utilisateur", "Archivist"} {
		if got := Describe("guide.md", title); got.Kind != "" {
			t.Errorf("%q: %+v", title, got)
		}
	}
}

func TestConfiguredLanguages(t *testing.T) {
	original := terms
	t.Cleanup(func() { terms = original })
	ru, err := loadTerms("ru", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := Configure("en", ""); err != nil {
		t.Fatal(err)
	}
	if Question(ru.Prod[0]).Active() || !Question("production today").Current {
		t.Fatal("English selection")
	}
	if err := Configure("ru,en", ""); err != nil {
		t.Fatal(err)
	}
	if q := Question(ru.Test[0] + " " + ru.Current[0] + " 2025-11-12"); q.Environment != "test" || !q.Current || q.AsOf != "2025-11-12" {
		t.Fatal(q)
	}
	if Describe("guide.md", strings.TrimSuffix(ru.Historical[0], "*")).Kind != "historical" {
		t.Fatal("archive")
	}
	dir := t.TempDir()
	data, _ := sources.ReadFile("dictionaries/en.yaml")
	write := func(b string) {
		if err := os.WriteFile(filepath.Join(dir, "en.yaml"), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(strings.Replace(string(data), "production", "live", 1))
	if err := Configure("en", dir); err != nil {
		t.Fatal(err)
	}
	if Question("live").Environment != "prod" || Question("production").Active() {
		t.Fatal("override")
	}
	for _, bad := range []string{"", "unknown: []", strings.Replace(string(data), "production", "prod's", 1), string(data) + "---\n", strings.Replace(string(data), "production", "test", 1)} {
		write(bad)
		if Configure("en", dir) == nil || !Question("live").Active() {
			t.Fatal("accepted invalid override")
		}
	}
	if Configure("../en", dir) == nil {
		t.Fatal("path accepted")
	}
}
