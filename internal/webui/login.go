package webui

import (
	"crypto/sha256"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/metrics"
)

const (
	loginPath    = "/ui/login"
	refusedParam = "refused"
	maxLoginBody = 8 << 10
)

// signedIn reports whether the request may read documents.
func (h *Handler) signedIn(r *http.Request) bool {
	if h.open {
		return true
	}
	_, ok, _ := h.sessions.read(r)
	return ok
}

// protected sends a visitor without a session to the sign-in and back.
func (h *Handler) protected(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.signedIn(r) {
			http.Redirect(w, r, loginPath+"?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

// fragment refuses a part of a page without a session: the script which asked
// for it leads the reader to the sign-in.
func (h *Handler) fragment(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.signedIn(r) {
			http.Error(w, "sign-in required", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// safeNext keeps the redirect after a sign-in on the pages of this interface.
func safeNext(next string) string {
	const fallback = "/ui/"
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" ||
		!strings.HasPrefix(next, "/ui/") || strings.Contains(next, `\`) || strings.Contains(u.Path, `\`) {
		return fallback
	}
	// Browsers resolve dot segments, also percent-encoded ones.
	cleaned := path.Clean(u.Path)
	if strings.HasSuffix(u.Path, "/") {
		cleaned += "/"
	}
	if !strings.HasPrefix(cleaned, "/ui/") || cleaned != u.Path ||
		cleaned == loginPath || strings.HasPrefix(cleaned, loginPath+"/") {
		return fallback
	}
	out := u.EscapedPath()
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

func (h *Handler) loginForm(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	_, ok, present := h.sessions.read(r)
	reason := r.URL.Query().Get(refusedParam)
	refused, known := oidcNotices[reason]
	known = known && h.oidc != nil
	if h.open || ok {
		// The profile asks for a new sign-in during a session, so it also has to
		// say why that failed.
		if page, _, _ := strings.Cut(next, "?"); ok && known && h.keys != nil && page == profilePath {
			next = profilePath + "?" + url.Values{refusedParam: {reason}}.Encode()
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	notice := ""
	if present {
		notice = "login_expired"
	}
	// A sign-in through OIDC which failed comes back here with its reason.
	if known {
		notice = refused
	}
	h.renderLogin(w, r, http.StatusOK, notice)
}

func (h *Handler) renderLogin(w http.ResponseWriter, r *http.Request, status int, notice string) {
	lang, t := h.language(w, r)
	data := h.view(lang, t, t["login_title"])
	data.CanSignIn = h.apiKey != ""
	if h.oidc != nil {
		data.OIDC = oidcPath + "?next=" + url.QueryEscape(safeNext(r.URL.Query().Get("next")))
	}
	if notice != "" {
		data.Notices = []string{t[notice]}
	}
	h.render(w, r, status, "login", data)
}

func (h *Handler) refuseLogin(w http.ResponseWriter, r *http.Request, status int, reason, notice string) {
	countRefusal(r, reason)
	h.renderLogin(w, r, status, notice)
}

// countRefusal records a failed sign-in. reason is one of a fixed set: nothing
// that a browser or a provider sent is logged.
func countRefusal(r *http.Request, reason string) {
	metrics.UILoginFailures.WithLabelValues(reason).Inc()
	slog.WarnContext(r.Context(), "web sign-in refused", "reason", reason)
}

// login starts a session for the API key. The form has no action, so the
// browser keeps the section of the requested page through the redirects.
func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	if err := h.crossOrigin.Check(r); err != nil {
		h.refuseLogin(w, r, http.StatusForbidden, "cross_origin", "login_cross_origin")
		return
	}
	next := safeNext(r.URL.Query().Get("next"))
	if h.open {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	peer, known := parseAddress(r.RemoteAddr)
	if plainRemote(r, known && h.trusted(peer)) {
		// The browser would drop the cookie and ask again and again.
		h.refuseLogin(w, r, http.StatusForbidden, "insecure", "login_insecure")
		return
	}
	client := clientID(h.clientAddress(r))
	if ok, wait := h.limiter.take(client); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		h.refuseLogin(w, r, http.StatusTooManyRequests, "rate_limited", "login_limited")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	// Hashes of equal length keep the comparison independent of the key.
	given, want := sha256.Sum256([]byte(r.PostFormValue("key"))), sha256.Sum256([]byte(h.apiKey))
	if h.apiKey == "" || subtle.ConstantTimeCompare(given[:], want[:]) != 1 {
		h.refuseLogin(w, r, http.StatusUnauthorized, "invalid_key", "login_invalid")
		return
	}
	h.limiter.refund(client)
	if err := h.sessions.start(w, r, session{Method: methodAPIKey}, false); err != nil {
		slog.ErrorContext(r.Context(), "web session could not be started")
		http.Error(w, "session unavailable", http.StatusInternalServerError)
		return
	}
	slog.InfoContext(r.Context(), "web sign-in", "method", methodAPIKey)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// logout removes the cookie from this browser. Sessions are not stored, so a
// copy of the cookie stays valid until it expires or a key changes.
func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if err := h.crossOrigin.Check(r); err != nil {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	h.sessions.end(w, r)
	http.Redirect(w, r, loginPath, http.StatusSeeOther)
}
