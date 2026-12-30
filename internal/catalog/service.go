package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

const (
	// Other replicas see a new workspace after this at the latest.
	refreshInterval = 10 * time.Second
	// Requests for an unknown workspace cannot make the database work more
	// often than this.
	refreshPause = time.Second
	loadTimeout  = 5 * time.Second
	probeTimeout = 45 * time.Second
	probes       = 2 // at a time in one process

	maxURL    = 512
	maxBranch = 200
	maxFolder = 256
)

// The fields of the form and the reasons to refuse one.
const (
	FieldName   = "name"
	FieldURL    = "url"
	FieldBranch = "branch"
	FieldFolder = "folder"

	CodeRequired      = "required"
	CodeInvalid       = "invalid"
	CodeTaken         = "taken"
	CodeAddress       = "address"
	CodeOverlap       = "overlap"
	CodeExcluded      = "excluded"
	CodeUnreachable   = "unreachable"
	CodeEmpty         = "empty"
	CodeBranchMissing = "branch_missing"
	CodeFolderMissing = "folder_missing"
	CodeBusy          = "busy"
	CodeTimeout       = "timeout"
)

// FieldError is a mistake which the sender of the form can correct. An empty
// Field concerns the form as a whole.
type FieldError struct{ Field, Code string }

func (e *FieldError) Error() string {
	return "workspace not added: " + strings.Trim(e.Field+" "+e.Code, " ")
}

// Request is what the form asks for.
type Request struct {
	ID     string `json:"i"` // of the form: the same one adds one workspace only
	Name   string `json:"n"`
	URL    string `json:"u"`
	Branch string `json:"b"`
	Folder string `json:"f"` // from the root of the repository, empty is all of it
}

// Entry is a source which the web interface added.
type Entry struct {
	Source      string
	WorkspaceID string
	Name        string // of the workspace
	PollCode    string // see indexer.FailureCode
	Polled      bool
	Suspended   string // the reason, empty for a source in use
}

// Editors decides who may add a workspace.
type Editors interface {
	CanEdit(owner personalkey.Owner) bool
	// CheckEditor returns personalkey.ErrDenied or personalkey.ErrUnavailable.
	CheckEditor(ctx context.Context, owner personalkey.Owner) error
}

// Options configure the catalog.
type Options struct {
	Store  store.CatalogStore
	Static []indexer.RepoConfig // the sources of the configuration
	// ReservedNames cannot name a new workspace while the built-in one has no
	// name of its own, since readers see it under one of them.
	ReservedNames []string
	// Editors is nil when nobody can add a workspace.
	Editors Editors
	// Probe checks a new source; indexer.ProbeGit when nil.
	Probe func(ctx context.Context, r indexer.RepoConfig) error
}

// Service keeps the sources of one process in step with the catalog.
type Service struct {
	options Options
	probing chan struct{}

	loading     chan struct{} // held while the catalog is read
	loadStarted time.Time     // of the latest successful read, guarded by loading
	lastTry     time.Time     // guarded by loading

	mu      sync.RWMutex
	current view
	add     func([]indexer.RepoConfig) int
}

// New builds the service. Start has to run before anything else.
func New(options Options) *Service {
	if options.Probe == nil {
		options.Probe = indexer.ProbeGit
	}
	return &Service{options: options, probing: make(chan struct{}, probes), loading: make(chan struct{}, 1)}
}

// Start records the configured workspaces in the catalog and returns the
// sources which this process serves.
func (s *Service) Start(ctx context.Context) ([]indexer.RepoConfig, error) {
	if err := s.options.Store.UpdateCatalog(ctx, s.mirror); err != nil {
		return nil, err
	}
	if err := s.load(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, entry := range s.current.suspended {
		slog.Warn("workspace of the web interface not used: the configuration rules it out",
			"source", entry.Source, "reason", entry.Reason)
	}
	return slices.Clone(s.current.repos), nil
}

// mirror writes the configuration into the catalog. Entries of the web
// interface are never changed, and what the configuration dropped is retired,
// not removed.
func (s *Service) mirror(current store.Catalog, _ store.NameUsed) (store.Catalog, error) {
	var delta store.Catalog
	configured := configuredWorkspaces(s.options.Static)
	have := make(map[string]store.CatalogWorkspace, len(current.Workspaces))
	for _, w := range current.Workspaces {
		have[w.ID] = w
	}
	for _, w := range configured {
		old, exists := have[w.ID]
		if exists && old.Origin == store.CatalogUI {
			continue
		}
		delta.Workspaces = append(delta.Workspaces, w)
	}
	for _, w := range current.Workspaces {
		if w.Origin == store.CatalogConfig && !w.Retired &&
			!slices.ContainsFunc(configured, func(c store.CatalogWorkspace) bool { return c.ID == w.ID }) {
			w.Retired = true
			delta.Workspaces = append(delta.Workspaces, w)
		}
	}
	added := make(map[string]bool, len(current.Sources))
	for _, src := range current.Sources {
		if src.Origin == store.CatalogUI {
			added[src.Name] = true
		}
	}
	names := make(map[string]bool, len(s.options.Static))
	for position, r := range s.options.Static {
		names[r.Name] = true
		if added[r.Name] || r.WorkspaceID == "" {
			continue
		}
		raw, err := definition(r)
		if err != nil {
			return store.Catalog{}, err
		}
		delta.Sources = append(delta.Sources, store.CatalogSource{Name: r.Name, Workspace: r.WorkspaceID,
			Origin: store.CatalogConfig, Position: position, Definition: raw})
	}
	for _, src := range current.Sources {
		if src.Origin == store.CatalogConfig && !src.Retired && !names[src.Name] {
			src.Retired = true
			delta.Sources = append(delta.Sources, src)
		}
	}
	return delta, nil
}

// load reads the catalog and hands new sources to the indexer.
func (s *Service) load(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()
	content, err := s.options.Store.LoadCatalog(ctx)
	if err != nil {
		return err
	}
	next := merge(s.options.Static, content)
	s.mu.Lock()
	// A source in use stays until it is explicitly retired.
	for _, r := range s.current.repos {
		if !slices.ContainsFunc(next.repos, func(n indexer.RepoConfig) bool { return n.Name == r.Name }) &&
			!slices.ContainsFunc(content.Sources, func(src store.CatalogSource) bool {
				return src.Name == r.Name && src.Origin == store.CatalogUI && src.Retired
			}) {
			next.repos = append(next.repos, r)
		}
	}
	s.current = next
	add := s.add
	s.mu.Unlock()
	if add != nil {
		add(next.repos)
	}
	return nil
}

// Bind sets who learns about new sources, normally Indexer.AddSources.
func (s *Service) Bind(add func([]indexer.RepoConfig) int) {
	s.mu.Lock()
	s.add = add
	repos := slices.Clone(s.current.repos)
	s.mu.Unlock()
	add(repos)
}

// Refresh reads the catalog, at most once in refreshPause, and returns only
// after a read which began after the call. A failed read keeps what is there.
func (s *Service) Refresh(ctx context.Context) error {
	arrived := time.Now()
	select {
	case s.loading <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.loading }()
	if s.loadStarted.After(arrived) {
		return nil
	}
	if wait := refreshPause - time.Since(s.lastTry); wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	started := time.Now()
	s.lastTry = started
	if err := s.load(ctx); err != nil {
		return err
	}
	s.loadStarted = started
	return nil
}

// Run refreshes until ctx ends.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := s.Refresh(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("catalog not read, the known workspaces stay")
			}
		case <-ctx.Done():
			return
		}
	}
}

// Observe records how a pass of a source of the web interface went.
func (s *Service) Observe(ctx context.Context, r indexer.RepoConfig, code string) {
	if slices.ContainsFunc(s.options.Static, func(c indexer.RepoConfig) bool { return c.Name == r.Name }) {
		return
	}
	if err := s.options.Store.SetSourcePoll(ctx, r.Name, code); err != nil && ctx.Err() == nil {
		slog.Warn("source state not recorded", "repo", r.Name)
	}
}

// Sources are those which this process serves.
func (s *Service) Sources() []indexer.RepoConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.current.repos)
}

// Suspended lists the entries of the web interface which are not used.
func (s *Service) Suspended() []Suspension {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.current.suspended)
}

// Confirm records that the index was rebuilt after the given clear, only if
// read names every source which the catalog serves now. Without anything read
// the catalog has to be empty: a source which is kept, served or not, waits for
// its pass.
func (s *Service) Confirm(ctx context.Context, read []string, cleared int64, index store.ClearMarker) error {
	return s.options.Store.ConfirmRebuilt(ctx, cleared, func(content store.Catalog) bool {
		if len(read) == 0 && slices.ContainsFunc(content.Sources, func(src store.CatalogSource) bool { return !src.Retired }) {
			return false
		}
		return !slices.ContainsFunc(merge(s.options.Static, content).repos, func(r indexer.RepoConfig) bool {
			return !slices.Contains(read, r.Name)
		})
	}, index)
}

// TakenNames are the names of configured sources which a source of the web
// interface has had before. The index of that one is kept apart from theirs.
func (s *Service) TakenNames() []string {
	var names []string
	for _, entry := range s.Suspended() {
		if entry.Reason == SuspendedSourceName {
			names = append(names, entry.Source)
		}
	}
	return names
}

// CanCreate reports whether an account may add workspaces. It does not ask the
// directory, which Create does.
func (s *Service) CanCreate(owner personalkey.Owner) bool {
	return s.options.Editors != nil && s.options.Editors.CanEdit(owner)
}

// SharedRepository is the address to offer in an empty form: the one which all
// configured Git sources read.
func (s *Service) SharedRepository() string {
	address := ""
	for _, r := range s.options.Static {
		if !r.IsGit() {
			continue
		}
		if address != "" && r.URL != address {
			return ""
		}
		address = r.URL
	}
	return address
}

// candidate turns a request into a source, without any use of the network.
func (s *Service) candidate(request Request) (indexer.RepoConfig, error) {
	var r indexer.RepoConfig
	refuse := func(field, code string) (indexer.RepoConfig, error) { return r, &FieldError{field, code} }
	switch {
	case request.Name == "":
		return refuse(FieldName, CodeRequired)
	case !ValidName(request.Name):
		return refuse(FieldName, CodeInvalid)
	case request.URL == "":
		return refuse(FieldURL, CodeRequired)
	case len(request.URL) > maxURL:
		return refuse(FieldURL, CodeInvalid)
	case request.Branch == "":
		return refuse(FieldBranch, CodeRequired)
	case len(request.Branch) > maxBranch:
		return refuse(FieldBranch, CodeInvalid)
	case len(request.Folder) > maxFolder:
		return refuse(FieldFolder, CodeInvalid)
	}
	remoteID, ok := repository(s.options.Static, request.URL)
	if !ok {
		return refuse(FieldURL, CodeAddress)
	}
	folder, err := sourcetree.NormalizeRoot(request.Folder)
	if err != nil {
		return refuse(FieldFolder, CodeInvalid)
	}
	r = indexer.RepoConfig{Name: "new", URL: request.URL, Branch: request.Branch, RemoteID: remoteID,
		Path: folder, ClientRoot: folder, SharedIndex: implicit(s.options.Static)}
	if r.ValidateGit() != nil {
		// The address is allowed, so the branch is what Git refuses.
		return refuse(FieldBranch, CodeInvalid)
	}
	if restrict(&r, s.options.Static) {
		return refuse(FieldFolder, CodeExcluded)
	}
	return r, nil
}

// fits checks a candidate against the workspaces which exist. first reports
// that it fills the empty built-in workspace instead of adding one.
func (s *Service) fits(content store.Catalog, name string, r indexer.RepoConfig) (first bool, err error) {
	now := merge(s.options.Static, content)
	first = len(s.options.Static) == 0 && !slices.ContainsFunc(content.Sources, func(src store.CatalogSource) bool {
		return src.Origin == store.CatalogUI && !src.Retired
	})

	taken := make(map[string]bool)
	for _, w := range configuredWorkspaces(s.options.Static) {
		if !w.Unnamed {
			taken[strings.ToLower(w.Name)] = true
		}
	}
	unnamed := implicit(s.options.Static)
	for _, w := range content.Workspaces {
		used := slices.ContainsFunc(content.Sources, func(src store.CatalogSource) bool {
			return src.Workspace == w.ID && src.Origin == store.CatalogUI && !src.Retired
		})
		if w.ID == DefaultID && implicit(s.options.Static) {
			unnamed = w.Unnamed
			used = !w.Unnamed
		}
		if used {
			taken[strings.ToLower(w.Name)] = true
		}
	}
	// The first source names the built-in workspace, with any name it likes.
	if unnamed && !first {
		for _, reserved := range append([]string{DefaultName}, s.options.ReservedNames...) {
			taken[strings.ToLower(reserved)] = true
		}
	}
	if taken[strings.ToLower(name)] {
		return false, &FieldError{FieldName, CodeTaken}
	}
	if slices.ContainsFunc(now.repos, func(other indexer.RepoConfig) bool { return Overlap(r, other) }) ||
		s.recorded(content, r) {
		return false, &FieldError{FieldFolder, CodeOverlap}
	}
	return first, nil
}

// recorded reports whether a source of the web interface holds the directory of
// a candidate, also one which is suspended now and returns later.
func (s *Service) recorded(content store.Catalog, r indexer.RepoConfig) bool {
	return slices.ContainsFunc(content.Sources, func(src store.CatalogSource) bool {
		var other indexer.RepoConfig
		if src.Origin != store.CatalogUI || src.Retired || json.Unmarshal(src.Definition, &other) != nil {
			return false
		}
		if remoteID, ok := repository(s.options.Static, other.URL); ok && remoteID != "" {
			other.RemoteID = remoteID
		}
		if Overlap(r, other) {
			return true
		}
		// A remote_id comes and goes with the configuration. The address stays.
		unnamed := r
		unnamed.RemoteID, other.RemoteID = "", ""
		return Overlap(unnamed, other)
	})
}

// Validate checks everything about a request which needs no Git server, so
// that a mistake shows before the sender signs in again.
func (s *Service) Validate(ctx context.Context, request Request) error {
	r, err := s.candidate(request)
	if err != nil {
		return err
	}
	content, err := s.options.Store.LoadCatalog(ctx)
	if err != nil {
		return personalkey.ErrUnavailable
	}
	if _, ok := byRequest(content, request.ID); ok {
		return nil
	}
	_, err = s.fits(content, request.Name, r)
	return err
}

func byRequest(content store.Catalog, id string) (store.CatalogSource, bool) {
	i := slices.IndexFunc(content.Sources, func(src store.CatalogSource) bool { return id != "" && src.RequestID == id })
	if i < 0 {
		return store.CatalogSource{}, false
	}
	return content.Sources[i], true
}

// Create adds a workspace for an account which may edit. It returns the name of
// the new source. Nothing is recorded unless the repository, the branch and the
// folder can be read, and the same request ID adds one workspace only. The
// errors are *FieldError, personalkey.ErrDenied and personalkey.ErrUnavailable.
func (s *Service) Create(ctx context.Context, owner personalkey.Owner, request Request) (string, error) {
	if s.options.Editors == nil {
		return "", personalkey.ErrDenied
	}
	entry, err := s.create(ctx, owner, request, nil, func(ctx context.Context) error {
		return s.options.Editors.CheckEditor(ctx, owner)
	})
	return entry.Source, err
}

// CreateFromMCP is keyed by the normalized request and its owner. Retrying
// with another key of the same owner does not create a second source.
func (s *Service) CreateFromMCP(ctx context.Context, keys *personalkey.Service, principal *personalkey.Principal, request Request) (Entry, error) {
	if principal == nil {
		return Entry{}, personalkey.ErrDenied
	}
	return s.create(ctx, principal.Owner, request, principal, func(ctx context.Context) error {
		return keys.CheckWorkspaceAccess(ctx, principal, personalkey.ScopeCreateWorkspace)
	})
}

func (s *Service) create(ctx context.Context, owner personalkey.Owner, request Request, principal *personalkey.Principal, check func(context.Context) error) (Entry, error) {
	separate := principal != nil
	if !separate && request.ID == "" {
		return Entry{}, personalkey.ErrDenied
	}
	if err := check(ctx); err != nil {
		return Entry{}, err
	}
	r, err := s.candidate(request)
	if err != nil {
		return Entry{}, err
	}
	if separate {
		fields, err := json.Marshal([]string{owner.Issuer, owner.Subject, request.Name, r.URL, r.Branch, r.Path})
		if err != nil {
			return Entry{}, personalkey.ErrUnavailable
		}
		request.ID = fmt.Sprintf("mcp-%x", sha256.Sum256(fields))
	}
	content, err := s.options.Store.LoadCatalog(ctx)
	if err != nil {
		return Entry{}, personalkey.ErrUnavailable
	}
	if existing, ok := byRequest(content, request.ID); ok {
		return s.repeated(ctx, owner, existing)
	}
	// Refused before any use of the network.
	if _, err := s.fits(content, request.Name, r); err != nil {
		return Entry{}, err
	}
	if err := s.probe(ctx, r); err != nil {
		return Entry{}, err
	}
	// The check of the repository can take a while.
	if err := check(ctx); err != nil {
		return Entry{}, err
	}

	var entry Entry
	var repeated *store.CatalogSource
	err = s.update(ctx, principal, personalkey.ScopeCreateWorkspace, func(content store.Catalog, used store.NameUsed) (store.Catalog, error) {
		if existing, ok := byRequest(content, request.ID); ok {
			repeated = &existing
			return store.Catalog{}, nil
		}
		first, err := s.fits(content, request.Name, r)
		if err != nil {
			return store.Catalog{}, err
		}
		id := DefaultID
		if !first || separate {
			id = freeID(content, s.options.Static, slug(request.Name))
		}
		source, err := freeSourceName(ctx, content, s.options.Static, id, used)
		if err != nil {
			return store.Catalog{}, err
		}
		entry = Entry{Source: source, WorkspaceID: id, Name: request.Name}
		row := r
		row.Name = source
		raw, err := definition(row)
		if err != nil {
			return store.Catalog{}, err
		}
		w := store.CatalogWorkspace{ID: id, Name: request.Name, Origin: store.CatalogUI,
			AuthorIssuer: owner.Issuer, AuthorSubject: owner.Subject}
		return store.Catalog{
			Workspaces: []store.CatalogWorkspace{w},
			Sources: []store.CatalogSource{{Name: source, Workspace: id, Origin: store.CatalogUI, Definition: raw,
				RequestID: request.ID, AuthorIssuer: owner.Issuer, AuthorSubject: owner.Subject}},
		}, nil
	})
	var refused *FieldError
	switch {
	case errors.As(err, &refused):
		return Entry{}, refused
	case errors.Is(err, personalkey.ErrDenied):
		return Entry{}, err
	case err != nil:
		slog.ErrorContext(ctx, "workspace not added", "reason", "store")
		return Entry{}, personalkey.ErrUnavailable
	case repeated != nil:
		return s.repeated(ctx, owner, *repeated)
	}
	slog.InfoContext(ctx, "workspace added", "source", entry.Source)
	// The workspace is recorded whether or not this read succeeds.
	if err := s.Refresh(context.WithoutCancel(ctx)); err != nil {
		slog.WarnContext(ctx, "catalog not read after adding a workspace")
	}
	return entry, nil
}

var (
	ErrUnknownWorkspace    = errors.New("workspace not found")
	ErrConfiguredWorkspace = errors.New("configured workspaces cannot be deleted through MCP")
)

// DeleteFromMCP retires catalog entries and keeps their IDs reserved. It does
// not modify Git or delete physical index data.
func (s *Service) DeleteFromMCP(ctx context.Context, keys *personalkey.Service, principal *personalkey.Principal, id string) error {
	if err := keys.CheckWorkspaceAccess(ctx, principal, personalkey.ScopeDeleteWorkspace); err != nil {
		return err
	}
	if !ValidID(id) {
		return ErrUnknownWorkspace
	}
	if id == DefaultID || slices.ContainsFunc(configuredWorkspaces(s.options.Static), func(w store.CatalogWorkspace) bool {
		return w.ID == id
	}) {
		return ErrConfiguredWorkspace
	}
	err := s.update(ctx, principal, personalkey.ScopeDeleteWorkspace, func(content store.Catalog, _ store.NameUsed) (store.Catalog, error) {
		i := slices.IndexFunc(content.Workspaces, func(w store.CatalogWorkspace) bool { return w.ID == id })
		if i < 0 {
			return store.Catalog{}, ErrUnknownWorkspace
		}
		w := content.Workspaces[i]
		if w.Origin != store.CatalogUI {
			return store.Catalog{}, ErrConfiguredWorkspace
		}
		if w.Retired {
			return store.Catalog{}, nil
		}
		w.Retired = true
		delta := store.Catalog{Workspaces: []store.CatalogWorkspace{w}}
		for _, src := range content.Sources {
			if src.Workspace == id && src.Origin == store.CatalogUI && !src.Retired {
				src.Retired = true
				delta.Sources = append(delta.Sources, src)
			}
		}
		return delta, nil
	})
	switch {
	case errors.Is(err, ErrUnknownWorkspace), errors.Is(err, ErrConfiguredWorkspace), errors.Is(err, personalkey.ErrDenied):
		return err
	case err != nil:
		slog.ErrorContext(ctx, "workspace not retired", "reason", "store")
		return personalkey.ErrUnavailable
	}
	if err := s.Refresh(context.WithoutCancel(ctx)); err != nil {
		slog.WarnContext(ctx, "catalog not read after retiring a workspace")
	}
	return nil
}

func (s *Service) update(ctx context.Context, principal *personalkey.Principal, scope personalkey.Scope, change func(store.Catalog, store.NameUsed) (store.Catalog, error)) error {
	if guarded, ok := s.options.Store.(interface {
		UpdateCatalogForKey(context.Context, *personalkey.Principal, personalkey.Scope, func(context.Context, personalkey.Owner) error, func(store.Catalog, store.NameUsed) (store.Catalog, error)) error
	}); ok && principal != nil {
		if s.options.Editors == nil {
			return personalkey.ErrDenied
		}
		return guarded.UpdateCatalogForKey(ctx, principal, scope, s.options.Editors.CheckEditor, change)
	}
	return s.options.Store.UpdateCatalog(ctx, change)
}

func (s *Service) repeated(ctx context.Context, owner personalkey.Owner, existing store.CatalogSource) (Entry, error) {
	if existing.AuthorIssuer != owner.Issuer || existing.AuthorSubject != owner.Subject {
		return Entry{}, personalkey.ErrDenied
	}
	if existing.Retired {
		return Entry{}, errors.New("workspace for this request was deleted")
	}
	if err := s.Refresh(ctx); err != nil {
		slog.WarnContext(ctx, "catalog not read")
	}
	entry := Entry{Source: existing.Name, WorkspaceID: existing.Workspace, Polled: !existing.PolledAt.IsZero(), PollCode: existing.PollCode}
	for _, suspended := range s.Suspended() {
		if suspended.Source == entry.Source {
			entry.Suspended = suspended.Reason
		}
	}
	return entry, nil
}

func (s *Service) probe(ctx context.Context, r indexer.RepoConfig) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	select {
	case s.probing <- struct{}{}:
		defer func() { <-s.probing }()
	case <-ctx.Done():
		return &FieldError{"", CodeBusy}
	}
	err := s.options.Probe(ctx, r)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		return &FieldError{FieldURL, CodeTimeout}
	case errors.Is(err, indexer.ErrProbeUnreachable):
		return &FieldError{FieldURL, CodeUnreachable}
	case errors.Is(err, indexer.ErrProbeEmpty):
		return &FieldError{FieldURL, CodeEmpty}
	case errors.Is(err, indexer.ErrProbeBranch):
		return &FieldError{FieldBranch, CodeBranchMissing}
	case errors.Is(err, indexer.ErrProbeFolder):
		return &FieldError{FieldFolder, CodeFolderMissing}
	}
	slog.WarnContext(ctx, "repository not checked")
	return personalkey.ErrUnavailable
}

func freeID(content store.Catalog, static []indexer.RepoConfig, base string) string {
	for n := 1; ; n++ {
		id := numbered(base, n)
		// "default" belongs to the built-in workspace.
		if id != DefaultID && id != "new" &&
			!slices.ContainsFunc(content.Workspaces, func(w store.CatalogWorkspace) bool { return w.ID == id }) &&
			!slices.ContainsFunc(static, func(r indexer.RepoConfig) bool { return r.WorkspaceID == id }) {
			return id
		}
	}
}

// freeSourceName finds a name which no source has and under which the index
// holds nothing. The first such number is taken; only ctx ends the search.
func freeSourceName(ctx context.Context, content store.Catalog, static []indexer.RepoConfig, id string, used store.NameUsed) (string, error) {
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		name := numbered("ui-"+id, n)
		if slices.ContainsFunc(content.Sources, func(s store.CatalogSource) bool { return s.Name == name }) ||
			slices.ContainsFunc(static, func(r indexer.RepoConfig) bool { return r.Name == name }) {
			continue
		}
		taken, err := used(ctx, name)
		if err != nil {
			return "", err
		}
		if !taken {
			return name, nil
		}
	}
}

// Status reads the state of a source of the web interface.
func (s *Service) Status(ctx context.Context, source string) (Entry, bool, error) {
	// So that the workspace is served here when its status shows.
	if err := s.Refresh(ctx); err != nil {
		return Entry{}, false, personalkey.ErrUnavailable
	}
	content, err := s.options.Store.LoadCatalog(ctx)
	if err != nil {
		return Entry{}, false, personalkey.ErrUnavailable
	}
	for _, src := range content.Sources {
		if src.Name != source || src.Origin != store.CatalogUI || src.Retired {
			continue
		}
		entry := Entry{Source: src.Name, WorkspaceID: src.Workspace, PollCode: src.PollCode, Polled: !src.PolledAt.IsZero()}
		for _, w := range content.Workspaces {
			if w.ID == src.Workspace {
				entry.Name = w.Name
			}
		}
		for _, suspended := range s.Suspended() {
			if suspended.Source == source {
				entry.Suspended = suspended.Reason
			}
		}
		return entry, true, nil
	}
	return Entry{}, false, nil
}
