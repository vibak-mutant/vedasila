package webui

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

// Adding a workspace is the one change of the installation which the interface
// makes. It needs what a new key with Editing needs: an account which may edit,
// and a confirmation by the provider that its session is still there.

const (
	newWorkspacePath = "/ui/new-workspace"
	statusPrefix     = "/ui/status/"
	// workspaceFlowPath takes the form. Only below oidcPath does the browser
	// send the cookies of the open sign-ins.
	workspaceFlowPath = oidcPath + "/workspaces"

	workspaceState      = freshState + "ws."
	workspaceFlowCookie = flowCookiePrefix + "ws"

	refusedWorkspaceRequest = "oidc_workspace_request"
	// statusRefresh is how often a status page which waits loads itself again.
	statusRefresh = 4
)

// workspaceFormAAD keeps the token of this form apart from that of the keys.
var workspaceFormAAD = []byte("vedasila-ui-workspace-form")

// The strings which explain the codes of the catalog and of a failed pass.
var (
	fieldErrorKeys = map[string]string{
		catalog.CodeRequired: "ws_error_required", catalog.CodeInvalid: "ws_error_invalid",
		catalog.CodeTaken: "ws_error_taken", catalog.CodeAddress: "ws_error_address",
		catalog.CodeOverlap: "ws_error_overlap", catalog.CodeExcluded: "ws_error_excluded",
		catalog.CodeUnreachable: "ws_error_unreachable",
		catalog.CodeEmpty:       "ws_error_empty", catalog.CodeBranchMissing: "ws_error_branch_missing",
		catalog.CodeFolderMissing: "ws_error_folder_missing", catalog.CodeBusy: "ws_error_busy",
		catalog.CodeTimeout: "ws_error_timeout",
	}
	suspensionKeys = map[string]string{
		catalog.SuspendedSourceName: "ws_suspended_source_name", catalog.SuspendedID: "ws_suspended_id",
		catalog.SuspendedName: "ws_suspended_name", catalog.SuspendedOverlap: "ws_suspended_overlap",
		catalog.SuspendedAddress: "ws_suspended_address", catalog.SuspendedExcluded: "ws_suspended_excluded",
	}
	failureKeys = map[string]string{
		indexer.FailureFolder: "ws_state_folder_missing", indexer.FailureGit: "ws_state_unreachable",
		indexer.FailureIndex: "ws_state_index_failed",
	}
)

// WorkspaceManager adds workspaces. *catalog.Service implements it and checks
// the account of the sender on its own.
type WorkspaceManager interface {
	CanCreate(owner personalkey.Owner) bool
	Validate(ctx context.Context, request catalog.Request) error
	Create(ctx context.Context, owner personalkey.Owner, request catalog.Request) (source string, err error)
	Status(ctx context.Context, source string) (catalog.Entry, bool, error)
	Suspended() []catalog.Suspension
	SharedRepository() string
	Refresh(ctx context.Context) error
}

// DefaultWorkspaceNames are the names under which readers see the built-in
// workspace before it has one of its own.
func DefaultWorkspaceNames() []string {
	dictionaries, err := loadDictionaries()
	if err != nil {
		return nil // New reports it
	}
	var names []string
	for _, t := range dictionaries {
		names = append(names, t["workspace_default"])
	}
	return names
}

// workspaceRequest is a form which waits for the provider to confirm the
// session. It travels in the encrypted cookie of the flow.
type workspaceRequest struct {
	Session string          `json:"s"` // the digest of the cookie of the session
	Request catalog.Request `json:"r"`
}

// workspaceForm is the page with the form.
type workspaceForm struct {
	T       dictionary
	Action  string
	Token   string
	Request catalog.Request
	// The message below each field, and that of the form as a whole.
	NameError, URLError, BranchError, FolderError string
	Warnings                                      []string
	Suspended                                     []string
}

// workspaceStatus is the page of a workspace which was added.
type workspaceStatus struct {
	T           dictionary
	Name, State string
	Open        string // the documents, once they can be shown
	Waiting     bool
	Failed      bool
}

func (h *Handler) creator(current session) bool {
	return h.manager != nil && current.Subject != "" && h.manager.CanCreate(h.owner(current))
}

// newWorkspace shows the empty form.
func (h *Handler) newWorkspace(w http.ResponseWriter, r *http.Request) {
	current, _, _ := h.sessions.read(r)
	reason := r.URL.Query().Get(refusedParam)
	notice := ""
	switch reason {
	case refusedLoginRequired:
		notice = "ws_session_ended"
	case refusedAccount:
		notice = "ws_account_changed"
	case refusedWorkspaceRequest:
		notice = "ws_not_confirmed"
	default:
		notice = oidcNotices[reason]
	}
	request := catalog.Request{URL: h.manager.SharedRepository(), Branch: "main"}
	h.renderWorkspaceForm(w, r, http.StatusOK, current, request, notice, nil)
}

var signInForWorkspace = oidcPath + "?" + url.Values{freshParam: {"1"}, "next": {newWorkspacePath}}.Encode()

// renderWorkspaceForm shows the form with what the sender has entered.
func (h *Handler) renderWorkspaceForm(w http.ResponseWriter, r *http.Request, status int, current session,
	request catalog.Request, notice string, refused *catalog.FieldError) {
	data := h.shell(w, r, "")
	h.sideTree(r, &data, "")
	t := data.T
	data.Title, data.Heading = t["ws_title"], t["ws_title"]
	data.AddWorkspace = ""
	if notice != "" {
		data.Notices = append(data.Notices, t[notice])
	}
	if !h.creator(current) {
		if current.Subject == "" {
			data.Message = t["ws_no_account"]
			data.SignIn = signInForWorkspace
		} else {
			data.Message = t["ws_denied"]
		}
		if status == http.StatusOK {
			status = http.StatusForbidden
		}
		h.render(w, r, status, "page", data)
		return
	}
	if notice == "ws_session_ended" {
		data.SignIn = signInForWorkspace
	}
	token, err := h.sessions.seal(newFormToken(current), workspaceFormAAD)
	if err != nil {
		slog.ErrorContext(r.Context(), "workspace form could not be sealed")
		http.Error(w, "page unavailable", http.StatusInternalServerError)
		return
	}
	form := &workspaceForm{T: t, Action: workspaceFlowPath, Token: token, Request: request}
	if refused != nil {
		message := t[fieldErrorKeys[refused.Code]]
		switch refused.Field {
		case catalog.FieldName:
			form.NameError = message
		case catalog.FieldURL:
			form.URLError = message
		case catalog.FieldBranch:
			form.BranchError = message
		case catalog.FieldFolder:
			form.FolderError = message
		default:
			data.Notices = append(data.Notices, message)
		}
	}
	form.Warnings = append(form.Warnings, t["ws_visibility"], t["ws_editing"])
	if h.globalWrites {
		form.Warnings = append(form.Warnings, t["ws_global_writes"])
	}
	if list := h.workspaces(); len(h.source.Repos()) > 0 && len(list) < 2 {
		form.Warnings = append(form.Warnings, t["ws_second"])
	}
	for _, entry := range h.manager.Suspended() {
		form.Suspended = append(form.Suspended, strings.NewReplacer("{name}", entry.Workspace,
			"{reason}", t[suspensionKeys[entry.Reason]]).Replace(t["ws_suspended"]))
	}
	data.NewWorkspace = form
	h.render(w, r, status, "page", data)
}

// createWorkspace accepts the form, refuses what needs no Git server to be
// refused, and lets the provider confirm the session. oidcCallback goes on with
// makeWorkspace.
func (h *Handler) createWorkspace(w http.ResponseWriter, r *http.Request) {
	if err := h.crossOrigin.Check(r); err != nil {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	current, ok, _ := h.sessions.read(r)
	if !ok {
		http.Redirect(w, r, loginPath+"?next="+url.QueryEscape(newWorkspacePath), http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxProfileBody)
	value := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	request := catalog.Request{Name: value("name"), URL: value("url"), Branch: value("branch"), Folder: value("folder")}
	refuse := func(status int, notice string, field *catalog.FieldError) {
		h.renderWorkspaceForm(w, r, status, current, request, notice, field)
	}
	if !h.creator(current) {
		refuse(http.StatusForbidden, "", nil)
		return
	}
	var form formToken
	if !h.sessions.unseal(r.PostFormValue("form"), workspaceFormAAD, &form) || !form.belongsTo(current) {
		refuse(http.StatusForbidden, "key_form_expired", nil)
		return
	}
	request.ID = form.ID
	if ok, wait := h.additions.take(current.Subject); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		refuse(http.StatusTooManyRequests, "key_too_often", nil)
		return
	}
	var refused *catalog.FieldError
	switch err := h.manager.Validate(r.Context(), request); {
	case errors.As(err, &refused):
		refuse(http.StatusUnprocessableEntity, "", refused)
		return
	case err != nil:
		refuse(http.StatusServiceUnavailable, "ws_unavailable", nil)
		return
	}
	pending := workspaceRequest{Session: current.id, Request: request}
	address, err := h.openFlow(w, r, oidcFlow{Next: newWorkspacePath, Workspace: &pending}, workspaceState,
		oauth2.SetAuthURLParam("prompt", "none"))
	switch {
	case err == nil:
	case errors.Is(err, errProviderUnavailable):
		refuse(http.StatusServiceUnavailable, "login_oidc_unavailable", nil)
		return
	case errors.Is(err, errNoCookieRoom):
		refuse(http.StatusBadRequest, "login_oidc_cookies", nil)
		return
	default:
		slog.ErrorContext(r.Context(), "workspace request could not be sealed")
		refuse(http.StatusInternalServerError, "ws_unavailable", nil)
		return
	}
	// Not a redirect, for the reason which issueKey gives.
	lang, t := h.language(w, r)
	data := h.view(lang, t, t["ws_title"])
	data.Continue, data.Confirming = address, t["ws_confirming"]
	w.Header().Set("Refresh", "0;url="+address)
	h.render(w, r, http.StatusOK, "continue", data)
}

// makeWorkspace adds a confirmed request and leads to its status. Sending the
// form again adds nothing further.
func (h *Handler) makeWorkspace(ctx context.Context, w http.ResponseWriter, r *http.Request, current session, request catalog.Request) {
	// Reading the repository can outlast the write timeout of the server.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(requestTimeout))
	source, err := h.manager.Create(ctx, h.owner(current), request)
	var refused *catalog.FieldError
	switch {
	case err == nil:
		http.Redirect(w, r, statusPrefix+url.PathEscape(source), http.StatusSeeOther)
	case errors.As(err, &refused):
		h.renderWorkspaceForm(w, r, http.StatusUnprocessableEntity, current, request, "", refused)
	case errors.Is(err, personalkey.ErrDenied):
		h.renderWorkspaceForm(w, r, http.StatusForbidden, current, request, "ws_denied", nil)
	default:
		h.renderWorkspaceForm(w, r, http.StatusServiceUnavailable, current, request, "ws_unavailable", nil)
	}
}

// status shows how far a new workspace is. It only reads.
func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	current, _, _ := h.sessions.read(r)
	if !h.creator(current) {
		h.missing(w, r)
		return
	}
	entry, found, err := h.manager.Status(r.Context(), r.PathValue("source"))
	if err != nil {
		h.renderWorkspaceForm(w, r, http.StatusServiceUnavailable, current, catalog.Request{Branch: "main"}, "ws_unavailable", nil)
		return
	}
	if !found {
		h.missing(w, r)
		return
	}
	repo, served := h.find(entry.Source)
	data := h.shell(w, r, entry.Source)
	h.sideTree(r, &data, entry.Source)
	t := data.T
	page := &workspaceStatus{T: t, Name: entry.Name}
	data.Title, data.Heading, data.Status = entry.Name, entry.Name, page
	switch {
	case entry.Suspended != "":
		page.State, page.Failed = t[suspensionKeys[entry.Suspended]], true
	case entry.Polled && entry.PollCode != "":
		page.State, page.Failed, page.Waiting = t[failureKeys[entry.PollCode]], true, true
	case !served || !entry.Polled || h.source.FirstPassPending(r.Context(), entry.Source):
		page.State, page.Waiting = t["ws_state_indexing"], true
	default:
		files, err := h.source.BrowseFiles(r.Context(), entry.Source)
		switch {
		case err != nil:
			page.State, page.Waiting = t["ws_state_indexing"], true
		case len(documentsOf(repo, files)) == 0:
			page.State, page.Open = t["ws_state_empty"], repoURL(entry.Source)
		default:
			page.State, page.Open = t["ws_state_ready"], repoURL(entry.Source)
		}
	}
	if page.Waiting {
		w.Header().Set("Refresh", strconv.Itoa(statusRefresh))
	}
	h.render(w, r, http.StatusOK, "page", data)
}
