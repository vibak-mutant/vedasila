package webui

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

const (
	profilePath    = "/ui/profile"
	maxProfileBody = 8 << 10
	// keyFlowPath takes the form for a new key. Only below oidcPath does the
	// browser send the cookies of the open sign-ins, which openFlow counts.
	keyFlowPath = oidcPath + "/keys"
)

// scopeTitles are the strings which name the kinds of access.
var scopeTitles = map[personalkey.Scope]string{
	personalkey.ScopeSearch:          "key_scope_search",
	personalkey.ScopeRead:            "key_scope_read",
	personalkey.ScopeEdit:            "key_scope_edit",
	personalkey.ScopeCreateWorkspace: "key_scope_workspace_create",
	personalkey.ScopeDeleteWorkspace: "key_scope_workspace_delete",
}

// KeyManager keeps the personal keys. *personalkey.Service implements it and
// checks the account of the owner on its own.
type KeyManager interface {
	Issue(ctx context.Context, owner personalkey.Owner, request personalkey.Request) (token string, key personalkey.Key, err error)
	List(ctx context.Context, owner personalkey.Owner) ([]personalkey.Key, error)
	Revoke(ctx context.Context, owner personalkey.Owner, id string) error
	// CanEdit reports whether the owner may have keys which edit documents.
	CanEdit(owner personalkey.Owner) bool
}

// profile is what the page of a reader shows besides the usual parts.
type profile struct {
	T        dictionary
	NewKey   string // shown once, in the answer to the form which made it
	Form     *keyForm
	SignIn   string // starts an ordinary sign-in, empty when it is not needed
	Token    string // protects the forms, see formToken
	Keys     []keyRow
	Unlisted bool // the keys could not be read
	// Everywhere tells that a key which edits does so in every workspace.
	Everywhere bool
}

type keyForm struct {
	Name             string
	Days             string
	Scopes           []choice // chosen beforehand
	Edit             editChoice
	WorkspaceActions []editChoice
	MaxDays          int
	MaxNameRunes     int
}

// editChoice is the access which changes documents. It is never chosen
// beforehand, and only an editor can choose it.
type editChoice struct {
	choice
	Allowed bool
}

type keyRow struct {
	ID, Name, Label, State             string
	Scopes                             []string
	Created, Expires, LastUsed, Revoke string
	Active                             bool // false also for a key whose owner may no longer edit
}

// formToken binds the forms of the page to the session they were made for. Its
// ID also names the one key which the form may make.
type formToken struct {
	Session string `json:"s"` // the digest of its cookie
	ID      string `json:"n"`
}

func newFormToken(s session) formToken { return formToken{Session: s.id, ID: rand.Text()} }

func (f formToken) belongsTo(s session) bool {
	return f.ID != "" && f.Session != "" && f.Session == s.id
}

// keyRequest is a form which was accepted and waits for the provider to confirm
// its session. It travels in the encrypted cookie of the flow, never in an
// address.
type keyRequest struct {
	Session string              `json:"s"` // the digest of the cookie of the session
	ID      string              `json:"i"` // of the form
	Name    string              `json:"n"`
	Days    int                 `json:"d"`
	Scopes  []personalkey.Scope `json:"a"`
}

// signInAddress starts an ordinary sign-in which returns to the profile.
var signInAddress = oidcPath + "?" + url.Values{freshParam: {"1"}, "next": {profilePath}}.Encode()

func (h *Handler) owner(s session) personalkey.Owner {
	return personalkey.Owner{Issuer: h.oidc.options.Issuer, Subject: s.Subject}
}

func (h *Handler) profile(w http.ResponseWriter, r *http.Request) {
	current, _, _ := h.sessions.read(r)
	// A sign-in or a confirmation which failed comes back here with its reason.
	// The session goes on as it was.
	reason := r.URL.Query().Get(refusedParam)
	h.renderProfile(w, r, http.StatusOK, current, oidcNotices[reason], func(page *profile) {
		if reason == refusedLoginRequired || reason == refusedAccount {
			page.SignIn = signInAddress
		}
	})
}

// renderProfile shows the page. edit changes it last.
func (h *Handler) renderProfile(w http.ResponseWriter, r *http.Request, status int, current session, notice string, edit func(*profile)) {
	data := h.shell(w, r, "")
	h.sideTree(r, &data, "")
	t := data.T
	data.Title, data.Heading = t["profile_title"], t["profile_title"]
	page := &profile{T: t, Everywhere: len(h.workspaces()) > 0}
	data.Profile = page
	if notice != "" {
		data.Notices = append(data.Notices, t[notice])
	}
	if current.Subject == "" {
		// The API key, or a session from before personal keys were switched on.
		data.Notices = append(data.Notices, t["profile_no_account"])
		page.SignIn = signInAddress
		h.render(w, r, status, "page", data)
		return
	}
	token, err := h.sessions.seal(newFormToken(current), formAAD)
	if err != nil {
		slog.ErrorContext(r.Context(), "profile form could not be sealed")
		http.Error(w, "page unavailable", http.StatusInternalServerError)
		return
	}
	page.Token = token
	canEdit := h.keys.CanEdit(h.owner(current))
	page.Form = &keyForm{Days: strconv.Itoa(personalkey.DefaultDays), MaxDays: personalkey.MaxDays, MaxNameRunes: personalkey.MaxNameRunes}
	for _, scope := range personalkey.DefaultScopes() {
		page.Form.Scopes = append(page.Form.Scopes, choice{Value: string(scope), Title: t[scopeTitles[scope]], Selected: true})
	}
	page.Form.Edit = editChoice{Allowed: canEdit, choice: choice{
		Value: string(personalkey.ScopeEdit), Title: t[scopeTitles[personalkey.ScopeEdit]],
	}}
	if h.manager != nil {
		for _, scope := range []personalkey.Scope{personalkey.ScopeCreateWorkspace, personalkey.ScopeDeleteWorkspace} {
			page.Form.WorkspaceActions = append(page.Form.WorkspaceActions, editChoice{Allowed: canEdit,
				choice: choice{Value: string(scope), Title: t[scopeTitles[scope]]}})
		}
	}
	keys, err := h.keys.List(r.Context(), h.owner(current))
	if err != nil {
		page.Unlisted = true
		if status == http.StatusOK {
			status = http.StatusServiceUnavailable
		}
	}
	now := h.sessions.now()
	for _, key := range keys {
		page.Keys = append(page.Keys, rowOf(key, t, now, canEdit))
	}
	if edit != nil {
		edit(page)
		if page.NewKey != "" {
			status = http.StatusOK
		}
	}
	h.render(w, r, status, "page", data)
}

func rowOf(key personalkey.Key, t dictionary, now time.Time, canEdit bool) keyRow {
	date := func(at time.Time) string { return at.UTC().Format("2006-01-02 15:04 UTC") }
	row := keyRow{
		ID: key.ID, Name: key.Name, Label: personalkey.Prefix + key.ID,
		Created: date(key.Created), Expires: date(key.Expires), LastUsed: t["key_never"],
	}
	if key.Expires.IsZero() {
		row.Expires = t["key_no_expiry"]
	}
	for _, scope := range key.Scopes {
		row.Scopes = append(row.Scopes, t[scopeTitles[scope]])
	}
	if key.LastUsed != nil {
		row.LastUsed = date(*key.LastUsed)
	}
	switch {
	case key.Active(now):
		row.Revoke = profilePath + "/keys/" + key.ID + "/revoke"
		// A key which edits is refused as a whole once its owner may not edit.
		row.Active = canEdit || !personalkey.RequiresEditor(key.Scopes)
		row.State = t["key_active"]
		if !row.Active {
			row.State = t["key_edit_blocked"]
		}
	case key.Revoked != nil:
		row.State = t["key_revoked"] + " " + date(*key.Revoked)
	default:
		row.State = t["key_expired"]
	}
	return row
}

// owned admits a form of the page: from this site, from the session it was made
// for, and only where that session names an account.
func (h *Handler) owned(next func(http.ResponseWriter, *http.Request, session, formToken)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h.crossOrigin.Check(r); err != nil {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		current, ok, _ := h.sessions.read(r)
		if !ok {
			http.Redirect(w, r, loginPath+"?next="+url.QueryEscape(profilePath), http.StatusSeeOther)
			return
		}
		if current.Subject == "" {
			h.renderProfile(w, r, http.StatusForbidden, current, "", nil)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxProfileBody)
		var form formToken
		if !h.sessions.unseal(r.PostFormValue("form"), formAAD, &form) || !form.belongsTo(current) {
			h.renderProfile(w, r, http.StatusForbidden, current, "key_form_expired", nil)
			return
		}
		next(w, r, current, form)
	}
}

// refuseKey shows the profile with the reason and what the reader has entered.
func (h *Handler) refuseKey(w http.ResponseWriter, r *http.Request, status int, current session, notice, name, days string, scopes []personalkey.Scope) {
	h.renderProfile(w, r, status, current, notice, func(page *profile) {
		page.Form.Name, page.Form.Days = name, days
		for i, scope := range page.Form.Scopes {
			page.Form.Scopes[i].Selected = slices.Contains(scopes, personalkey.Scope(scope.Value))
		}
		page.Form.Edit.Selected = page.Form.Edit.Allowed && slices.Contains(scopes, personalkey.ScopeEdit)
		for i := range page.Form.WorkspaceActions {
			action := &page.Form.WorkspaceActions[i]
			action.Selected = action.Allowed && slices.Contains(scopes, personalkey.Scope(action.Value))
		}
	})
}

// forwardKeyForm lets the browser send the form for a new key again, unchanged, to
// keyFlowPath, which checks it anew. The form itself keeps the address it has in
// earlier releases: pages which are open during an update work with either.
func (h *Handler) forwardKeyForm(w http.ResponseWriter, r *http.Request, _ session, _ formToken) {
	http.Redirect(w, r, keyFlowPath, http.StatusTemporaryRedirect)
}

// issueKey accepts the form for a new key and lets the provider confirm that the
// reader still has a session there: the cookie of this site alone, which may
// have been left behind, makes no key. The provider asks the reader nothing
// (prompt=none), and oidcCallback goes on with makeKey.
func (h *Handler) issueKey(w http.ResponseWriter, r *http.Request, current session, form formToken) {
	name, days := strings.TrimSpace(r.PostFormValue("name")), strings.TrimSpace(r.PostFormValue("days"))
	request := keyRequest{Session: current.id, ID: form.ID, Name: name}
	for _, scope := range r.PostForm["scope"] {
		request.Scopes = append(request.Scopes, personalkey.Scope(scope))
	}
	refuse := func(status int, notice string) {
		h.refuseKey(w, r, status, current, notice, name, days, request.Scopes)
	}
	if ok, wait := h.issues.take(current.Subject); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		refuse(http.StatusTooManyRequests, "key_too_often")
		return
	}
	// The box is disabled for other readers, but anybody can send its value.
	if personalkey.RequiresEditor(request.Scopes) && !h.keys.CanEdit(h.owner(current)) {
		refuse(http.StatusForbidden, "key_edit_denied")
		return
	}
	parsedDays, err := strconv.Atoi(days)
	request.Days = parsedDays
	if err != nil || !request.key().Valid() {
		refuse(http.StatusBadRequest, "key_invalid")
		return
	}
	address, err := h.openFlow(w, r, oidcFlow{Next: profilePath, Key: &request}, keyState, oauth2.SetAuthURLParam("prompt", "none"))
	switch {
	case err == nil:
	case errors.Is(err, errProviderUnavailable):
		refuse(http.StatusServiceUnavailable, "login_oidc_unavailable")
		return
	case errors.Is(err, errNoCookieRoom):
		refuse(http.StatusBadRequest, "login_oidc_cookies")
		return
	default:
		slog.ErrorContext(r.Context(), "key request could not be sealed")
		refuse(http.StatusInternalServerError, "key_unavailable")
		return
	}
	// Not a redirect: browsers apply the form-action of the policy also to where
	// the answer to a form leads, and the provider is another origin.
	lang, t := h.language(w, r)
	data := h.view(lang, t, t["profile_title"])
	data.Continue = address
	w.Header().Set("Refresh", "0;url="+address)
	h.render(w, r, http.StatusOK, "continue", data)
}

func (k keyRequest) key() personalkey.Request {
	return personalkey.Request{Name: k.Name, Days: k.Days, Scopes: k.Scopes, RequestID: k.ID}
}

// makeKey makes the key of a confirmed request and shows it in this answer only.
// Sending the form again makes no other one. What may have changed since the
// form was sent is checked again. ctx ends with the session and bounds only the
// making of the key, not the answer.
func (h *Handler) makeKey(ctx context.Context, w http.ResponseWriter, r *http.Request, current session, request keyRequest) {
	refuse := func(status int, notice string) {
		h.refuseKey(w, r, status, current, notice, request.Name, strconv.Itoa(request.Days), request.Scopes)
	}
	if personalkey.RequiresEditor(request.Scopes) && !h.keys.CanEdit(h.owner(current)) {
		refuse(http.StatusForbidden, "key_edit_denied")
		return
	}
	token, _, err := h.keys.Issue(ctx, h.owner(current), request.key())
	switch {
	case err == nil:
		h.renderProfile(w, r, http.StatusOK, current, "", func(page *profile) { page.NewKey = token })
	case errors.Is(err, personalkey.ErrRequest):
		refuse(http.StatusBadRequest, "key_invalid")
	case errors.Is(err, personalkey.ErrDenied):
		refuse(http.StatusForbidden, "key_denied")
	case errors.Is(err, personalkey.ErrLimit):
		refuse(http.StatusUnprocessableEntity, "key_limit")
	case errors.Is(err, personalkey.ErrRepeated):
		h.renderProfile(w, r, http.StatusConflict, current, "key_repeated", nil)
	default:
		refuse(http.StatusServiceUnavailable, "key_unavailable")
	}
}

func (h *Handler) revokeKey(w http.ResponseWriter, r *http.Request, current session, _ formToken) {
	switch err := h.keys.Revoke(r.Context(), h.owner(current), r.PathValue("id")); {
	case err == nil:
		http.Redirect(w, r, profilePath, http.StatusSeeOther)
	case errors.Is(err, personalkey.ErrNotFound):
		h.renderProfile(w, r, http.StatusNotFound, current, "key_not_found", nil)
	default:
		h.renderProfile(w, r, http.StatusServiceUnavailable, current, "key_unavailable", nil)
	}
}
