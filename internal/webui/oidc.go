package webui

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"

	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

const (
	oidcPath = loginPath + "/oidc"
	// OIDCCallbackPath is where the provider returns the browser to.
	OIDCCallbackPath = oidcPath + "/callback"

	// A flow is one sign-in between its start and the return of the browser.
	flowCookiePrefix = "vedasila_ui_oidc_"
	flowTTL          = 10 * time.Minute
	// maxFlows is how many sign-ins of one browser may be open at once, one for
	// each tab.
	maxFlows = 3
	// maxFlowCookie bounds the name and value of one flow cookie. A browser
	// takes 4096 bytes, but the answer which sets the cookie also has to fit the
	// 4 KiB which nginx by default keeps for all headers of an answer.
	maxFlowCookie = 2400
	// maxCookieLine bounds all cookies which the browser returns together, also
	// those of other applications on this host: common proxies refuse a header
	// line of more than 8 KiB. sessionRoom of it is left for a session.
	maxCookieLine = 8000
	sessionRoom   = 800
	// maxReturn bounds the address to return to with its section. Escaped once
	// more as a parameter, percent signs grow it by two thirds, and that still
	// has to fit a request line of 8 KiB.
	maxReturn = 4096

	providerTimeout = 10 * time.Second
	// A provider which failed to answer is not asked again for this long.
	providerRetry = 5 * time.Second

	maxUserName = 64 // runes shown in the header

	// freshParam starts an ordinary sign-in also during a session: the one of the
	// provider may have ended, or this one names no account.
	freshParam = "fresh"
	// freshState begins the state of what the profile starts. It leads back there
	// also when the cookie of the flow is gone or had no room for the address,
	// and grants nothing.
	freshState = "fresh."
	// keyState begins the state of the confirmation of a new key. Its cookie has
	// one name, so that a browser holds only the last request.
	keyState      = freshState + "key."
	keyFlowCookie = flowCookiePrefix + "key"
)

// Why a sign-in through OIDC was refused, for metrics and logs, with the text
// which the reader gets.
const (
	refusedState       = "oidc_state"
	refusedProvider    = "oidc_provider"
	refusedUnavailable = "oidc_unavailable"
	refusedExchange    = "oidc_exchange"
	refusedIDToken     = "oidc_id_token"
	refusedAccessToken = "oidc_access_token"
	refusedScope       = "oidc_scope"
	refusedGroup       = "oidc_group"
	refusedCookies     = "oidc_cookies"
	refusedLimit       = "rate_limited"

	// The confirmation of a new key, see issueKey.
	refusedLoginRequired = "oidc_login_required"
	refusedAccount       = "oidc_account"
	refusedKeyRequest    = "oidc_key_request"
)

var oidcNotices = map[string]string{
	refusedState:       "login_oidc_state",
	refusedProvider:    "login_oidc_failed",
	refusedUnavailable: "login_oidc_unavailable",
	refusedExchange:    "login_oidc_failed",
	refusedIDToken:     "login_oidc_failed",
	refusedAccessToken: "login_oidc_forbidden",
	refusedScope:       "login_oidc_forbidden",
	refusedGroup:       "login_oidc_forbidden",
	refusedCookies:     "login_oidc_cookies",
	refusedLimit:       "login_limited",

	refusedLoginRequired: "key_session_ended",
	refusedAccount:       "key_account_changed",
	refusedKeyRequest:    "key_not_confirmed",

	refusedWorkspaceRequest: "ws_not_confirmed",
}

// OIDCOptions describe the client of the interface at the OpenID provider which
// also issues the access tokens of the MCP endpoint.
type OIDCOptions struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string // the public address of OIDCCallbackPath
	// Audience and Scopes are what the MCP endpoint requires of an access token.
	// The scopes are requested, and a change of either ends the sessions.
	Audience string
	Scopes   []string
	// Group admits only readers whose access token names it. Empty admits all.
	Group string
	// Authorize applies the rules of the MCP endpoint to an access token. It is
	// the only judge of one: a sign-in must not grant more than /mcp.
	Authorize func(accessToken string) (*auth.Claims, error)
}

// rules names everything that decided about a sign-in. Sessions are bound to it,
// so that a new restriction also applies to readers who are signed in.
func (o OIDCOptions) rules() string {
	out, _ := json.Marshal([]any{o.Issuer, o.ClientID, o.Audience, o.Scopes, o.Group}) // strings only
	return string(out)
}

// ValidateRedirectURL accepts the address of OIDCCallbackPath as a browser
// reaches it. Plain HTTP is for loopback: elsewhere a browser drops the cookies.
func ValidateRedirectURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != OIDCCallbackPath || u.RawPath != "" ||
		strings.ContainsAny(raw, "?#") ||
		u.Scheme != "https" && (u.Scheme != "http" || !loopbackHost(u.Host)) {
		return errors.New("must be an HTTPS address, or HTTP on loopback, with the path " + OIDCCallbackPath)
	}
	return nil
}

type oidcClient struct {
	options OIDCOptions
	secure  bool // the browser reaches the interface over HTTPS
	owners  bool // sessions name the account, for personal keys
	http    *http.Client
	now     func() time.Time

	// The provider is discovered by the first sign-in and then kept.
	discovery singleflight.Group
	mu        sync.Mutex
	provider  *oidcProvider
	failed    time.Time
}

type oidcProvider struct {
	config   oauth2.Config
	verifier *oidc.IDTokenVerifier
}

func newOIDCClient(o OIDCOptions, now func() time.Time) (*oidcClient, error) {
	if o.Issuer == "" || o.ClientID == "" || o.ClientSecret == "" || o.Authorize == nil {
		return nil, errors.New("web sign-in through OIDC requires an issuer, a client and the token rules of the MCP endpoint")
	}
	if err := ValidateRedirectURL(o.RedirectURL); err != nil {
		return nil, errors.New("web OIDC redirect URL " + err.Error())
	}
	return &oidcClient{
		options: o, now: now, secure: strings.HasPrefix(o.RedirectURL, "https:"),
		http: &http.Client{
			Timeout: providerTimeout,
			// The client secret and the code go to the configured provider only.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

var errProviderUnavailable = errors.New("identity provider unavailable")

// discover returns the provider. Its errors can quote addresses and answers, so
// they end here.
func (c *oidcClient) discover(ctx context.Context) (*oidcProvider, error) {
	known := func() (*oidcProvider, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.provider, c.provider != nil || c.now().Sub(c.failed) < providerRetry
	}
	if p, settled := known(); settled {
		if p == nil {
			return nil, errProviderUnavailable
		}
		return p, nil
	}
	result := c.discovery.DoChan("provider", func() (any, error) {
		// Shared by every waiting sign-in, so it outlives the first of them. The
		// HTTP client bounds its time.
		p, err := c.fetchProvider(context.WithoutCancel(ctx))
		c.mu.Lock()
		defer c.mu.Unlock()
		if err != nil {
			c.failed = c.now()
			return nil, errProviderUnavailable
		}
		c.provider = p
		return p, nil
	})
	select {
	case <-ctx.Done():
		return nil, errProviderUnavailable
	case r := <-result:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.(*oidcProvider), nil
	}
}

func (c *oidcClient) fetchProvider(ctx context.Context) (*oidcProvider, error) {
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, c.http), c.options.Issuer)
	if err != nil {
		return nil, err
	}
	var metadata struct {
		AuthMethods []string `json:"token_endpoint_auth_methods_supported"`
	}
	if err := provider.Claims(&metadata); err != nil {
		return nil, err
	}
	endpoint := provider.Endpoint()
	for _, address := range []string{endpoint.AuthURL, endpoint.TokenURL} {
		if u, err := url.Parse(address); err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
			return nil, errors.New("discovery names no usable endpoint")
		}
	}
	// Basic authentication is the default of OpenID Connect Discovery. Trying
	// both, as the library would, sends a code twice.
	endpoint.AuthStyle = oauth2.AuthStyleInHeader
	if len(metadata.AuthMethods) > 0 && !slices.Contains(metadata.AuthMethods, "client_secret_basic") {
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	scopes := []string{oidc.ScopeOpenID}
	for _, scope := range c.options.Scopes {
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	return &oidcProvider{
		config: oauth2.Config{
			ClientID: c.options.ClientID, ClientSecret: c.options.ClientSecret,
			RedirectURL: c.options.RedirectURL, Endpoint: endpoint, Scopes: scopes,
		},
		verifier: provider.Verifier(&oidc.Config{ClientID: c.options.ClientID, Now: c.now}),
	}, nil
}

// oidcFlow is the state of one sign-in. It lives in an encrypted cookie of the
// browser which started it, so that no other browser can finish it.
type oidcFlow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Expires  int64  `json:"exp"`
	// Return holds Next and Section compressed: a letter outside ASCII takes six
	// to twelve bytes of an address. Nothing secret is compressed with them.
	Return  []byte `json:"r"`
	Next    string `json:"-"`
	Section string `json:"-"`
	// Key is the key to make once the provider confirms its session. Such a flow
	// starts no session here.
	Key *keyRequest `json:"k,omitempty"`
	// Workspace is the workspace to add once the provider confirms its session,
	// in the same way.
	Workspace *workspaceRequest `json:"w,omitempty"`
}

// pack fills Return. It reports false for an address which is too long.
func (f *oidcFlow) pack() bool {
	address := withSection(f.Next, f.Section)
	if len(address) > maxReturn {
		return false
	}
	var out bytes.Buffer
	w, err := flate.NewWriter(&out, flate.BestCompression)
	if err != nil {
		return false
	}
	if _, err := io.WriteString(w, address); err != nil || w.Close() != nil {
		return false
	}
	f.Return = out.Bytes()
	return true
}

func (f *oidcFlow) unpack() bool {
	address, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(f.Return)), maxReturn))
	// An escaped address holds no other #.
	f.Next, f.Section, _ = strings.Cut(string(address), "#")
	return err == nil
}

var errNoCookieRoom = errors.New("no room for the cookie of a sign-in")

// sealFlow returns the cookie value of a flow within room bytes. An address
// which does not fit loses its query and section, then all of it. A new sign-in
// from the profile then keeps an empty address, which is shorter than any other
// and which oidcCallback reads as the profile. If that is still too long, the
// error is errNoCookieRoom.
func (h *Handler) sealFlow(flow oidcFlow, room int) (string, error) {
	page, _, _ := strings.Cut(flow.Next, "?")
	last := safeNext("")
	if page == profilePath && strings.HasPrefix(flow.State, freshState) {
		last = ""
	}
	for _, shorter := range []oidcFlow{flow, {Next: page}, {Next: last}} {
		flow.Next, flow.Section = shorter.Next, shorter.Section
		if !flow.pack() {
			continue
		}
		if sealed, err := h.sessions.seal(flow, flowAAD); err != nil || len(sealed) <= room {
			return sealed, err
		}
	}
	return "", errNoCookieRoom
}

// cookieSize is what a cookie takes of the header line, with "=" and "; ".
func cookieSize(name, value string) int { return len(name) + len(value) + 3 }

// flowCookieName gives each sign-in a cookie of its own: several tabs may sign
// in at once.
func flowCookieName(state string) string {
	if strings.HasPrefix(state, keyState) {
		return keyFlowCookie
	}
	if strings.HasPrefix(state, workspaceState) {
		return workspaceFlowCookie
	}
	sum := sha256.Sum256([]byte(state))
	return flowCookiePrefix + hex.EncodeToString(sum[:8])
}

func (h *Handler) flowCookie(name, value string, maxAge int, r *http.Request) *http.Cookie {
	cookie := h.sessions.cookie(r, value, maxAge)
	cookie.Name, cookie.Path = name, oidcPath
	cookie.Secure = cookie.Secure || h.oidc.secure
	return cookie
}

// sectionOf reads a fragment as the browser writes it and returns it escaped.
func sectionOf(raw string) string {
	decoded, err := url.PathUnescape(raw)
	if err != nil || !utf8.ValidString(decoded) {
		return ""
	}
	return (&url.URL{Fragment: decoded}).EscapedFragment()
}

func withSection(address, section string) string {
	if section == "" {
		return address
	}
	return address + "#" + section
}

// refuseOIDC leads back to the sign-in, which says why and keeps the requested
// page. The redirect also takes the code out of the address.
func (h *Handler) refuseOIDC(w http.ResponseWriter, r *http.Request, flow oidcFlow, reason string) {
	countRefusal(r, reason)
	query := url.Values{"next": {safeNext(flow.Next)}, refusedParam: {reason}}
	http.Redirect(w, r, withSection(loginPath+"?"+query.Encode(), flow.Section), http.StatusSeeOther)
}

// oidcStart sends the browser to the provider.
func (h *Handler) oidcStart(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	flow := oidcFlow{Next: safeNext(query.Get("next")), Section: sectionOf(query.Get("section"))}
	fresh := h.oidc.owners && query.Get(freshParam) != ""
	if h.signedIn(r) && !fresh {
		http.Redirect(w, r, withSection(flow.Next, flow.Section), http.StatusSeeOther)
		return
	}
	prefix := ""
	if fresh {
		prefix = freshState
	}
	address, err := h.openFlow(w, r, flow, prefix)
	switch {
	case err == nil:
		http.Redirect(w, r, address, http.StatusSeeOther)
	case errors.Is(err, errProviderUnavailable):
		h.refuseOIDC(w, r, flow, refusedUnavailable)
	case errors.Is(err, errNoCookieRoom):
		// Cookies of other applications fill the line. They are not ours to remove.
		h.refuseOIDC(w, r, flow, refusedCookies)
	default:
		slog.ErrorContext(r.Context(), "web session could not be started")
		http.Error(w, "session unavailable", http.StatusInternalServerError)
	}
}

// openFlow sets the cookie of a flow and returns the address of the provider
// which continues it. The prefix begins its state.
func (h *Handler) openFlow(w http.ResponseWriter, r *http.Request, flow oidcFlow, prefix string, params ...oauth2.AuthCodeOption) (string, error) {
	provider, err := h.oidc.discover(r.Context())
	if err != nil {
		return "", err
	}
	flow.State, flow.Nonce, flow.Verifier = prefix+oauth2.GenerateVerifier(), oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	flow.Expires = h.sessions.now().Add(flowTTL).Unix()
	name := flowCookieName(flow.State)
	// Below oidcPath, where every flow starts, the browser sends the cookies as it
	// will on its return.
	var open []*http.Cookie
	left := maxCookieLine - sessionRoom
	// Count the line as it was sent: r.Cookies leaves out what it cannot parse.
	for _, line := range r.Header.Values("Cookie") {
		for part := range strings.SplitSeq(line, ";") {
			if part = strings.TrimSpace(part); part != "" {
				left -= len(part) + len("; ")
			}
		}
	}
	for _, cookie := range r.Cookies() {
		// An open sign-in can give way, and a session has its own room. A former
		// request for a key is replaced by the new cookie of the same name.
		flows := strings.HasPrefix(cookie.Name, flowCookiePrefix)
		if flows && cookie.Name != name {
			open = append(open, cookie)
		}
		if flows || cookie.Name == cookieName {
			left += cookieSize(cookie.Name, cookie.Value)
		}
	}
	sealed, err := h.sealFlow(flow, min(maxFlowCookie, left)-cookieSize(name, ""))
	if err != nil {
		return "", err
	}
	// The oldest sign-ins give way, which browsers send first (RFC 6265, 5.4).
	left -= cookieSize(name, sealed)
	for _, cookie := range open {
		left -= cookieSize(cookie.Name, cookie.Value)
	}
	for len(open) > 0 && (len(open) >= maxFlows || left < 0) {
		http.SetCookie(w, h.flowCookie(open[0].Name, "", -1, r))
		left += cookieSize(open[0].Name, open[0].Value)
		open = open[1:]
	}
	http.SetCookie(w, h.flowCookie(name, sealed, int(flowTTL/time.Second), r))
	params = append(params, oidc.Nonce(flow.Nonce), oauth2.S256ChallengeOption(flow.Verifier))
	return provider.config.AuthCodeURL(flow.State, params...), nil
}

// takeFlow returns the sign-in which this browser started with the state, and
// removes it: it is finished once, with or without success.
func (h *Handler) takeFlow(w http.ResponseWriter, r *http.Request, state string) (oidcFlow, bool) {
	name := flowCookieName(state)
	for _, cookie := range r.CookiesNamed(name) {
		var flow oidcFlow
		if !h.sessions.unseal(cookie.Value, flowAAD, &flow) || !flow.unpack() ||
			subtle.ConstantTimeCompare([]byte(flow.State), []byte(state)) != 1 {
			continue
		}
		http.SetCookie(w, h.flowCookie(name, "", -1, r))
		return flow, h.sessions.now().Before(time.Unix(flow.Expires, 0))
	}
	return oidcFlow{}, false
}

// needsSignIn are the errors with which a provider refuses a request without
// questions, because it would have to ask the reader (OpenID Connect Core
// 3.1.2.6).
var needsSignIn = []string{"login_required", "interaction_required", "account_selection_required", "consent_required"}

// oidcCallback finishes a sign-in: the browser returns from the provider with a
// code, which the server exchanges for the tokens. They are checked and dropped.
// The confirmation of a new key returns here too and then makes the key.
func (h *Handler) oidcCallback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	flow, ok := h.takeFlow(w, r, query.Get("state"))
	// Without its cookie, or with one which had no room for the address.
	if flow.Next == "" && h.oidc.owners && strings.HasPrefix(query.Get("state"), freshState) {
		flow.Next = profilePath
		if strings.HasPrefix(query.Get("state"), workspaceState) {
			flow.Next = newWorkspacePath
		}
	}
	if !ok {
		reason := refusedState
		if strings.HasPrefix(query.Get("state"), keyState) {
			reason = refusedKeyRequest // also when the page with the key is loaded again
		}
		if strings.HasPrefix(query.Get("state"), workspaceState) {
			reason = refusedWorkspaceRequest
		}
		h.refuseOIDC(w, r, flow, reason)
		return
	}
	// RFC 9207: an answer which names another issuer belongs to another provider.
	if issuer := query.Get("iss"); issuer != "" && issuer != h.oidc.options.Issuer {
		h.refuseOIDC(w, r, flow, refusedProvider)
		return
	}
	if query.Get("error") != "" || query.Get("code") == "" {
		reason := refusedProvider
		if (flow.Key != nil || flow.Workspace != nil) && slices.Contains(needsSignIn, query.Get("error")) {
			reason = refusedLoginRequired
		}
		// What the sender of the workspace form entered is not lost.
		if pending := flow.Workspace; pending != nil {
			if current, ok, _ := h.sessions.read(r); ok && current.id == pending.Session && h.manager != nil {
				countRefusal(r, reason)
				notice := oidcNotices[reason]
				if reason == refusedLoginRequired {
					notice = "ws_session_ended"
				}
				h.renderWorkspaceForm(w, r, http.StatusOK, current, pending.Request, notice, nil)
				return
			}
		}
		h.refuseOIDC(w, r, flow, reason)
		return
	}
	var current session
	if flow.Key != nil {
		// Only the session which sent the form gets the key.
		if current, ok, _ = h.sessions.read(r); !ok || h.keys == nil || current.Subject == "" || current.id != flow.Key.Session {
			h.refuseOIDC(w, r, flow, refusedAccount)
			return
		}
	}
	if flow.Workspace != nil {
		if current, ok, _ = h.sessions.read(r); !ok || h.manager == nil || current.Subject == "" || current.id != flow.Workspace.Session {
			h.refuseOIDC(w, r, flow, refusedAccount)
			return
		}
	}
	// Each attempt costs the provider a request.
	client := clientID(h.clientAddress(r))
	if ok, _ := h.limiter.take(client); !ok {
		h.refuseOIDC(w, r, flow, refusedLimit)
		return
	}
	started, reason := h.oidc.finish(r.Context(), query.Get("code"), flow)
	if reason != "" {
		h.refuseOIDC(w, r, flow, reason)
		return
	}
	h.limiter.refund(client)
	if flow.Workspace != nil {
		left := time.Unix(current.Expires, 0).Sub(h.sessions.now())
		if left <= 0 || started.Subject != current.Subject {
			h.refuseOIDC(w, r, flow, refusedAccount)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), left)
		defer cancel()
		h.makeWorkspace(ctx, w, r, current, flow.Workspace.Request)
		return
	}
	if flow.Key != nil {
		// The session may have ended while the provider answered, and it may end
		// while the account is checked.
		left := time.Unix(current.Expires, 0).Sub(h.sessions.now())
		if left <= 0 || started.Subject != current.Subject {
			h.refuseOIDC(w, r, flow, refusedAccount)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), left)
		defer cancel()
		h.makeKey(ctx, w, r, current, *flow.Key)
		return
	}
	if err := h.sessions.start(w, r, started, h.oidc.secure); err != nil {
		slog.ErrorContext(r.Context(), "web session could not be started")
		http.Error(w, "session unavailable", http.StatusInternalServerError)
		return
	}
	slog.InfoContext(r.Context(), "web sign-in", "method", methodOIDC)
	http.Redirect(w, r, withSection(safeNext(flow.Next), flow.Section), http.StatusSeeOther)
}

// finish exchanges the code and checks both tokens: the ID token says that this
// client signed the reader in now, the access token that /mcp admits the reader.
// It returns the session to start or the reason of the refusal. The errors of
// the libraries can quote tokens and answers and are not passed on.
func (c *oidcClient) finish(ctx context.Context, code string, flow oidcFlow) (started session, reason string) {
	provider, err := c.discover(ctx)
	if err != nil {
		return session{}, refusedUnavailable
	}
	ctx = oidc.ClientContext(ctx, c.http)
	tokens, err := provider.config.Exchange(ctx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		var answer *oauth2.RetrieveError
		if errors.As(err, &answer) && answer.Response != nil && answer.Response.StatusCode < 500 {
			return session{}, refusedExchange
		}
		return session{}, refusedUnavailable
	}
	raw, _ := tokens.Extra("id_token").(string)
	idToken, err := provider.verifier.Verify(ctx, raw)
	if err != nil || subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(flow.Nonce)) != 1 {
		return session{}, refusedIDToken
	}
	var identity struct {
		AuthorizedParty   string          `json:"azp"`
		Name              json.RawMessage `json:"name"`
		PreferredUsername string          `json:"preferred_username"`
		Email             string          `json:"email"`
	}
	if err := idToken.Claims(&identity); err != nil ||
		// OpenID Connect Core 3.1.3.7: among several audiences azp names the client.
		identity.AuthorizedParty != c.options.ClientID && (identity.AuthorizedParty != "" || len(idToken.Audience) > 1) {
		return session{}, refusedIDToken
	}
	if idToken.AccessTokenHash != "" && idToken.VerifyAccessToken(tokens.AccessToken) != nil {
		return session{}, refusedIDToken
	}
	claims, err := c.options.Authorize(tokens.AccessToken)
	switch {
	case errors.Is(err, auth.ErrInsufficientScope):
		return session{}, refusedScope
	case err != nil:
		return session{}, refusedAccessToken
	case c.options.Group != "" && !slices.Contains(claims.Groups, c.options.Group):
		return session{}, refusedGroup
	}
	started.Method = methodOIDC
	if c.owners {
		// The keys of a reader belong to the account which both tokens name.
		if claims.Subject != "" && claims.Subject != idToken.Subject {
			return session{}, refusedIDToken
		}
		if personalkey.ValidSubject(claims.Subject) {
			started.Subject = claims.Subject
		}
	}
	// An optional display claim must not affect sign-in.
	var fullName string
	_ = json.Unmarshal(identity.Name, &fullName)
	for _, name := range []string{fullName, claims.PreferredUsername, identity.PreferredUsername, claims.Email, identity.Email} {
		if started.User = displayName(name); started.User != "" {
			break
		}
	}
	return started, ""
}

// displayName keeps a claim fit for the header and the size of a cookie.
func displayName(claim string) string {
	name := []rune(strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, claim)))
	if len(name) > maxUserName {
		return string(name[:maxUserName-1]) + "…"
	}
	return string(name)
}
