// Package oidctest is a local OpenID provider for tests. It checks what a real
// one checks of an authorization code flow with PKCE, and a test can change the
// tokens it issues.
package oidctest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	keyID = "synthetic-key"
	// DiscoveryPath and JWKSPath are below the issuer.
	DiscoveryPath = "/.well-known/openid-configuration"
	JWKSPath      = "/jwks"
)

func newKey() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
}

var signingKey, foreignKey = sync.OnceValue(newKey), sync.OnceValue(newKey)

// Provider signs in one reader without asking. Change its fields only between
// requests.
type Provider struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string // the only one registered
	Audience     string // of the access token
	Name         string // preferred_username

	// AuthMethods are the announced ways to authenticate at the token endpoint.
	// Only these are accepted.
	AuthMethods []string
	// EditIDToken and EditAccessToken change the claims before they are signed.
	EditIDToken     func(jwt.MapClaims)
	EditAccessToken func(jwt.MapClaims)
	// ForeignIDToken and ForeignAccessToken sign with a key which is not published.
	ForeignIDToken     bool
	ForeignAccessToken bool
	// Intercept answers a request instead of the provider if it returns true.
	Intercept func(http.ResponseWriter, *http.Request) bool

	// SignedOut is the error which refuses a request without questions
	// (prompt=none), such as login_required. Any other request signs the reader in
	// again and clears it. Empty means that the reader has a session here.
	SignedOut string
	// StatusID and StatusSecret are the client which may view the accounts.
	StatusID     string
	StatusSecret string
	// StatusScope is what the status client has to request for the Admin API to
	// accept its token. Empty asks for nothing.
	StatusScope string
	// MembersOnly lets the status client view the members of GroupPath only.
	MembersOnly bool

	mu       sync.Mutex
	codes    map[string]url.Values // the authorization request of each unused code
	issued   []string
	calls    map[string]int
	accounts map[string]Account
	service  string // the valid token of the status client
	scoped   bool   // it carries StatusScope
}

// Subject is the account of the reader.
const Subject = "reader-1"

// Account is what the Admin API of Keycloak tells about a user.
type Account struct {
	Username      string
	Disabled      bool
	ServiceClient string
	Groups        []string // full paths
}

const realmPath = "/realms/docs"

// NewKeycloak starts a provider with the addresses of a Keycloak realm and the
// part of its Admin API which reads accounts. The reader is in GroupPath.
func NewKeycloak(t testing.TB) *Provider {
	p := New(t)
	p.Issuer += realmPath
	p.StatusID, p.StatusSecret = "vedasila-status", "synthetic-status-secret-marker"
	p.SetAccount(Subject, &Account{Username: p.Name, Groups: []string{GroupPath}})
	return p
}

// GroupPath is the group of the reader of NewKeycloak.
const GroupPath = "/staff/kb-readers"

// SetAccount replaces an account, or deletes it if account is nil.
func (p *Provider) SetAccount(id string, account *Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account == nil {
		delete(p.accounts, id)
		return
	}
	p.accounts[id] = *account
}

// DropServiceToken ends the token of the status client before its time.
func (p *Provider) DropServiceToken() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.service = ""
}

func (p *Provider) serviceToken(w http.ResponseWriter, r *http.Request) {
	id, secret, _ := r.BasicAuth()
	if p.StatusID == "" || id != p.StatusID || secret != p.StatusSecret || r.PostFormValue("grant_type") != "client_credentials" {
		answer(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	token := rand.Text()
	p.mu.Lock()
	p.service, p.issued = token, append(p.issued, token)
	p.scoped = p.StatusScope == "" || slices.Contains(strings.Fields(r.PostFormValue("scope")), p.StatusScope)
	p.mu.Unlock()
	answer(w, http.StatusOK, map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": 300})
}

// account answers for the user and, with groups, for the groups.
func (p *Provider) account(groups bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		p.mu.Lock()
		allowed := p.scoped && p.service != "" && r.Header.Get("Authorization") == "Bearer "+p.service
		account, found := p.accounts[id]
		p.mu.Unlock()
		if !allowed {
			answer(w, http.StatusUnauthorized, map[string]string{"error": "HTTP 401 Unauthorized"})
			return
		}
		if p.MembersOnly && !slices.Contains(account.Groups, GroupPath) {
			answer(w, http.StatusForbidden, map[string]string{"error": "HTTP 403 Forbidden"})
			return
		}
		if !found {
			answer(w, http.StatusNotFound, map[string]string{"error": "User not found"})
			return
		}
		if groups {
			first, _ := strconv.Atoi(r.URL.Query().Get("first"))
			count, _ := strconv.Atoi(r.URL.Query().Get("max"))
			first = min(first, len(account.Groups))
			page := []map[string]string{}
			for _, group := range account.Groups[first:min(first+count, len(account.Groups))] {
				page = append(page, map[string]string{"name": path.Base(group), "path": group})
			}
			answer(w, http.StatusOK, page)
			return
		}
		user := map[string]any{"id": id, "username": account.Username, "enabled": !account.Disabled}
		if account.ServiceClient != "" {
			user["serviceAccountClientId"] = account.ServiceClient
		}
		answer(w, http.StatusOK, user)
	}
}

// New starts a provider which stops with the test.
func New(t testing.TB) *Provider {
	t.Helper()
	p := &Provider{
		ClientID: "vedasila-ui", ClientSecret: "synthetic-client-secret-marker",
		Audience: "https://kb.example.org/mcp", Name: "ada.reader",
		AuthMethods: []string{"client_secret_basic", "client_secret_post"},
		codes:       make(map[string]url.Values), calls: make(map[string]int),
		accounts: make(map[string]Account),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+DiscoveryPath, p.discovery)
	mux.HandleFunc("GET "+JWKSPath, p.keys)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("POST /protocol/openid-connect/token", p.serviceToken)
	mux.HandleFunc("GET /admin"+realmPath+"/users/{id}", p.account(false))
	mux.HandleFunc("GET /admin"+realmPath+"/users/{id}/groups", p.account(true))
	mux.Handle(realmPath+"/", http.StripPrefix(realmPath, mux))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.calls[r.URL.Path]++
		p.mu.Unlock()
		if p.Intercept != nil && p.Intercept(w, r) {
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	p.Issuer = server.URL
	return p
}

// Calls is how often a path was requested.
func (p *Provider) Calls(path string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[path]
}

// Issued returns every code and token given out, which nobody may log.
func (p *Provider) Issued() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.issued)
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	answer(w, http.StatusOK, map[string]any{
		"issuer": p.Issuer, "authorization_endpoint": p.Issuer + "/authorize",
		"token_endpoint": p.Issuer + "/token", "jwks_uri": p.Issuer + JWKSPath,
		"response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"token_endpoint_auth_methods_supported": p.AuthMethods,
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (p *Provider) keys(w http.ResponseWriter, _ *http.Request) {
	public := signingKey().PublicKey
	answer(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": keyID,
		"n": base64.RawURLEncoding.EncodeToString(public.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(public.E)).Bytes()),
	}}})
}

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	challenge, err := base64.RawURLEncoding.DecodeString(q.Get("code_challenge"))
	if q.Get("client_id") != p.ClientID || q.Get("redirect_uri") != p.RedirectURL || q.Get("response_type") != "code" ||
		!slices.Contains(strings.Fields(q.Get("scope")), "openid") || q.Get("state") == "" || q.Get("nonce") == "" ||
		q.Get("code_challenge_method") != "S256" || err != nil || len(challenge) != sha256.Size {
		http.Error(w, "invalid authorization request", http.StatusBadRequest)
		return
	}
	result := url.Values{"state": {q.Get("state")}, "iss": {p.Issuer}}
	p.mu.Lock()
	if q.Get("prompt") == "none" && p.SignedOut != "" {
		result.Set("error", p.SignedOut)
	} else {
		p.SignedOut = ""
		code := rand.Text()
		p.codes[code] = q
		p.issued = append(p.issued, code)
		result.Set("code", code)
	}
	p.mu.Unlock()
	http.Redirect(w, r, p.RedirectURL+"?"+result.Encode(), http.StatusFound)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, code string) { answer(w, status, map[string]string{"error": code}) }
	method := "client_secret_basic"
	id, secret, basic := r.BasicAuth()
	if basic {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		method, id, secret = "client_secret_post", r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	if id != p.ClientID || secret != p.ClientSecret || !slices.Contains(p.AuthMethods, method) {
		refuse(http.StatusUnauthorized, "invalid_client")
		return
	}
	code := r.PostFormValue("code")
	p.mu.Lock()
	request, ok := p.codes[code]
	delete(p.codes, code)
	p.mu.Unlock()
	challenge := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if !ok || r.PostFormValue("grant_type") != "authorization_code" || r.PostFormValue("redirect_uri") != p.RedirectURL ||
		base64.RawURLEncoding.EncodeToString(challenge[:]) != request.Get("code_challenge") {
		refuse(http.StatusBadRequest, "invalid_grant")
		return
	}
	now := time.Now()
	accessToken := p.AccessToken(request.Get("scope"))
	hash := sha256.Sum256([]byte(accessToken))
	claims := jwt.MapClaims{
		"iss": p.Issuer, "sub": Subject, "aud": p.ClientID, "azp": p.ClientID, "nonce": request.Get("nonce"),
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "preferred_username": p.Name,
		"at_hash": base64.RawURLEncoding.EncodeToString(hash[:sha256.Size/2]),
	}
	if p.EditIDToken != nil {
		p.EditIDToken(claims)
	}
	idToken := p.sign(claims, p.ForeignIDToken)
	answer(w, http.StatusOK, map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": 300, "id_token": idToken})
}

// AccessToken issues an access token with the given scopes as the token endpoint
// does.
func (p *Provider) AccessToken(scope string) string {
	now := time.Now()
	claims := jwt.MapClaims{
		"iss": p.Issuer, "sub": Subject, "aud": p.Audience, "azp": p.ClientID, "scope": scope,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "preferred_username": p.Name,
	}
	if p.EditAccessToken != nil {
		p.EditAccessToken(claims)
	}
	return p.sign(claims, p.ForeignAccessToken)
}

func (p *Provider) sign(claims jwt.MapClaims, foreign bool) string {
	key := signingKey()
	if foreign {
		key = foreignKey()
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = keyID
	raw, err := token.SignedString(key)
	if err != nil {
		panic(fmt.Sprintf("sign: %v", err))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.issued = append(p.issued, raw)
	return raw
}
