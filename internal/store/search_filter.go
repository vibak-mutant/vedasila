package store

import (
	"fmt"
	"slices"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

type SearchScope string

const (
	ScopeOperational SearchScope = "operational"
	ScopeResearch    SearchScope = "research"
	ScopeArchive     SearchScope = "archive"
	ScopeAll         SearchScope = "all"
)

// CorpusRoots contains disjoint, repository-relative directory prefixes.
type CorpusRoots struct {
	Research string `json:"research"`
	Archive  string `json:"archive"`
}

// SearchVersions identifies the published revision of each verified file.
// Snapshots must remain immutable while a search is using them.
type SearchVersions map[string]map[string]string

func (versions SearchVersions) Allows(repo, path, revision string) bool {
	return revision != "" && versions[repo][path] == revision
}

// SearchFilter intersects repository visibility with corpus membership.
// A nil Repos slice is unrestricted; a non-nil empty slice matches nothing.
// The zero scope leaves corpus membership unrestricted for storage and REST callers.
type SearchFilter struct {
	Scope SearchScope
	Repos []string
	Roots map[string]CorpusRoots
	// A nil snapshot imposes no revision check. An empty one admits no files.
	Versions SearchVersions
	// Exclude applies immediately, even while rows from earlier polls still exist.
	Exclude map[string][]string
	// Prefixes restricts results to the current indexed directory per repository.
	// Values are clean repository-relative paths without a trailing slash.
	Prefixes map[string]string

	// bindings holds what PinSources set. The store adds it to each query.
	bindings []SourceBinding
}

func (f SearchFilter) Category(repo, path string) SearchScope {
	if roots, ok := f.Roots[repo]; ok {
		switch {
		case strings.HasPrefix(path, roots.Archive):
			return ScopeArchive
		case strings.HasPrefix(path, roots.Research):
			return ScopeResearch
		}
	}
	return ScopeOperational
}

func (f SearchFilter) allowsRepo(repo string) bool {
	return f.Repos == nil || slices.Contains(f.Repos, repo)
}

func (f SearchFilter) Matches(repo, path string) bool {
	if dir := f.Prefixes[repo]; dir != "" && !strings.HasPrefix(path, dir+"/") {
		return false
	}
	return f.allowsRepo(repo) && !sourcetree.IsExcluded(path, f.Exclude[repo]) &&
		(f.Scope == "" || f.Scope == ScopeAll || f.Scope == f.Category(repo, path))
}

func (f SearchFilter) matchesChunk(repo, path, hash string) bool {
	return f.Matches(repo, path) && (f.Versions == nil || f.Versions.Allows(repo, path, TrackingVersion(hash)))
}

// SearchRepos returns the eligible sources before applying the path predicate.
func (f SearchFilter) SearchRepos() []string {
	if !f.specialized() {
		return f.Repos
	}
	return f.classifiedRepos()
}

func (f SearchFilter) classifiedRepos() []string {
	repos := make([]string, 0, len(f.Roots))
	for repo := range f.Roots {
		if f.allowsRepo(repo) {
			repos = append(repos, repo)
		}
	}
	slices.Sort(repos)
	return repos
}

func (f SearchFilter) specialized() bool {
	return f.Scope == ScopeResearch || f.Scope == ScopeArchive
}

// predicate is appended inside each candidate leg before ranking and LIMIT.
// Placeholders hold repository names and full, slash-terminated path prefixes.
func (f SearchFilter) predicate(args ...any) (string, []any) {
	var conditions string
	bind := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	if repos := f.SearchRepos(); repos != nil {
		conditions = " AND repo = ANY(" + bind(repos) + "::text[])"
	}
	if f.bindings != nil {
		conditions += boundRepos(bind(f.bindings))
	}
	// A changed source directory can leave rows from a previous poll in the index.
	for repo, dir := range f.Prefixes {
		if dir != "" && f.allowsRepo(repo) {
			conditions += " AND (repo <> " + bind(repo) + " OR starts_with(path, " + bind(dir+"/") + "))"
		}
	}
	// Exclude exact paths and their descendants before ranking. Literal
	// prefixes keep underscores and percent signs from matching siblings.
	for repo, dirs := range f.Exclude {
		if len(dirs) == 0 || !f.allowsRepo(repo) {
			continue
		}
		var blocked []string
		for _, dir := range dirs {
			arg := bind(dir)
			blocked = append(blocked, "path = "+arg+" OR starts_with(path, "+arg+" || '/')")
		}
		conditions += " AND NOT (repo = " + bind(repo) + " AND (" + strings.Join(blocked, " OR ") + "))"
	}
	switch f.Scope {
	case "", ScopeAll:
	case ScopeOperational, ScopeResearch, ScopeArchive:
		var groups []string
		for _, repo := range f.classifiedRepos() {
			roots := f.Roots[repo]
			group := "repo = " + bind(repo)
			switch f.Scope {
			case ScopeResearch:
				group += " AND starts_with(path, " + bind(roots.Research) + ")"
			case ScopeArchive:
				group += " AND starts_with(path, " + bind(roots.Archive) + ")"
			default:
				group += " AND (starts_with(path, " + bind(roots.Research) + ") OR starts_with(path, " + bind(roots.Archive) + "))"
			}
			groups = append(groups, "("+group+")")
		}
		if len(groups) > 0 {
			conditions += " AND "
			if f.Scope == ScopeOperational {
				conditions += "NOT "
			}
			conditions += "(" + strings.Join(groups, " OR ") + ")"
		}
	default:
		conditions += " AND FALSE"
	}
	return conditions, args
}

func (f SearchFilter) chunkPredicate(args ...any) (string, string, []any) {
	return f.versionPredicate("split_part(hash, '@', 1)", args...)
}

func (f SearchFilter) headingPredicate(args ...any) (string, string, []any) {
	return f.versionPredicate(`(SELECT v.blob_sha FROM heading_file_versions v
		WHERE v.repo = document_headings.repo AND v.path = document_headings.path)`, args...)
}

func (f SearchFilter) versionPredicate(revision string, args ...any) (string, string, []any) {
	where, args := f.predicate(args...)
	if f.Versions == nil {
		return where, "", args
	}
	// Bind the snapshot once. A scalar lookup keeps the ordered HNSW scan
	// available and avoids expanding the source tree on every candidate leg.
	condition := fmt.Sprintf(" AND NULLIF(jsonb_extract_path_text($%d::jsonb, repo, path), '') = %s", len(args)+1, revision)
	return where, condition, append(args, f.Versions)
}

// nearestCTEs expects the query vector in $1. Sparse categories use exact
// distance over their eligible rows. Use iterative HNSW for the broader MCP
// scopes and public snapshots, falling back to exact neighbors when the scan
// cannot fill the candidate pool.
func (f SearchFilter) nearestCTEs(table, keys, where, verified, limit string) string {
	selectRows := "SELECT " + keys + ", embedding <=> $1::vector AS distance"
	from := " FROM " + table + " WHERE true" + where
	exact := " ORDER BY (embedding <=> $1::vector) + 0, " + keys + " LIMIT " + limit
	approx := " ORDER BY embedding <=> $1::vector LIMIT "
	switch {
	case f.specialized():
		return "nearest AS (" + selectRows + from + verified + exact + ")"
	case verified == "" && f.Scope == "":
		return "nearest AS (" + selectRows + from + approx + limit + ")"
	}
	approximate := "approximate AS MATERIALIZED (" + selectRows + from + approx + limit + "),\n"
	if verified != "" {
		// Qualify the HNSW candidates after its bounded scan, before taking
		// the leg's top results. If too few survive, search the verified corpus
		// exactly, including revisions beyond the HNSW scan budget.
		approximate = "public_window AS MATERIALIZED (" + selectRows + ", (true" + verified + ") AS verified" +
			from + approx + "(" + limit + ") * 2),\n" +
			"approximate AS MATERIALIZED (SELECT " + keys + ", distance FROM public_window WHERE verified ORDER BY distance LIMIT " + limit + "),\n"
	}
	return approximate +
		"shortfall AS (SELECT count(*) < " + limit + " AS needed FROM approximate),\n" +
		"nearest AS (SELECT * FROM approximate WHERE NOT (SELECT needed FROM shortfall) UNION ALL (" +
		selectRows + from + verified + " AND (SELECT needed FROM shortfall)" + exact + "))"
}
