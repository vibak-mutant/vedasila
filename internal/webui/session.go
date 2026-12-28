package webui

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
)

// DefaultSessionTTL applies when no session lifetime is configured.
const DefaultSessionTTL = 12 * time.Hour

// MinSessionKeyLength is the shortest accepted cookie encryption secret.
const MinSessionKeyLength = 32

const (
	cookieName = "vedasila_ui"
	// The cookie reaches the web interface only, never /mcp.
	cookiePath = "/ui/"
)

// How a session was started.
const (
	methodAPIKey = "api_key"
	methodOIDC   = "oidc"
)

// session is the whole state of a signed-in reader. It lives in an encrypted
// and authenticated cookie; the server keeps nothing.
type session struct {
	Method string `json:"m"`
	// Binding ties a session to the credential that started it, where that
	// credential can be replaced by the operator.
	Binding []byte `json:"b,omitempty"`
	// User names the reader in the header. It grants nothing.
	User string `json:"u,omitempty"`
	// Subject is the account of the reader at the issuer of the binding. It is
	// kept only where personal keys are offered. Former releases also kept the
	// time of the sign-in as "a" and "f", which must get no other meaning.
	Subject string `json:"s,omitempty"`
	// PackedSubject replaces Subject inside a cookie where that does not fit: JSON
	// may escape a character to six bytes, Base64 has the same length for any.
	// Opening the cookie restores Subject. Releases which do not know the field
	// see a session without an account, which manages no keys.
	PackedSubject []byte `json:"p,omitempty"`

	Issued  int64 `json:"iat"`
	Expires int64 `json:"exp"`

	// id is the digest of the cookie, which tells sessions of one account apart.
	id string
}

type sessions struct {
	aead cipher.AEAD
	// bindings ties the sessions of each offered method to its current
	// credential or rules. A session of any other method is not accepted.
	bindings map[string][]byte
	readers  []byte // the key of the names which reader gives
	ttl      time.Duration
	now      func() time.Time
}

// The purpose of a sealed value, so that none passes for one of another kind.
var (
	sessionAAD = []byte("vedasila ui session v1")
	flowAAD    = []byte("vedasila ui oidc flow v1")
	formAAD    = []byte("vedasila ui profile form v1")
)

// newSessions derives the cookie keys from secret. An empty secret is replaced
// by a random one, so that the sessions end with the process. oidcRules names
// what decides about a sign-in through OIDC, empty when that is not offered.
func newSessions(secret, apiKey, oidcRules string, ttl time.Duration, now func() time.Time) (*sessions, error) {
	material := []byte(secret)
	if secret == "" {
		material = make([]byte, 32)
		if _, err := rand.Read(material); err != nil {
			return nil, err
		}
	} else if len(secret) < MinSessionKeyLength {
		return nil, errors.New("web session key is too short")
	}
	derive := func(purpose string) ([]byte, error) {
		return hkdf.Key(sha256.New, material, nil, "vedasila ui "+purpose+" v1", 32)
	}
	encryption, err := derive("encryption")
	if err != nil {
		return nil, err
	}
	readers, err := derive("reader name")
	if err != nil {
		return nil, err
	}
	bindings := make(map[string][]byte)
	bind := func(method, purpose, value string) error {
		key, err := derive(purpose)
		if err != nil {
			return err
		}
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(value))
		bindings[method] = mac.Sum(nil)
		return nil
	}
	if err := bind(methodAPIKey, "api key binding", apiKey); err != nil {
		return nil, err
	}
	if oidcRules != "" {
		if err := bind(methodOIDC, "oidc binding", oidcRules); err != nil {
			return nil, err
		}
	}
	block, err := aes.NewCipher(encryption)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	return &sessions{aead: aead, bindings: bindings, readers: readers, ttl: ttl, now: now}, nil
}

// reader names the session of a request for the scripts, which keep the
// favourites and the history of a reader under it. The name tells nothing about
// the cookie or the reader, and a new sign-in gives another one. It is empty
// without a session.
func (s *sessions) reader(r *http.Request) string {
	for _, cookie := range r.CookiesNamed(cookieName) {
		if _, ok := s.open(cookie.Value); ok {
			mac := hmac.New(sha256.New, s.readers)
			mac.Write([]byte(cookie.Value))
			return hex.EncodeToString(mac.Sum(nil)[:16])
		}
	}
	return ""
}

func (s *sessions) seal(value any, purpose []byte) (string, error) {
	plain, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nil, nil, plain, purpose)), nil
}

// unseal reads a value which this server sealed for the same purpose.
func (s *sessions) unseal(value string, purpose []byte, out any) bool {
	sealed, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return false
	}
	plain, err := s.aead.Open(nil, nil, sealed, purpose)
	return err == nil && json.Unmarshal(plain, out) == nil
}

// open accepts a cookie value that this server issued, that has not expired and
// whose credential is still the configured one.
func (s *sessions) open(value string) (session, bool) {
	var out session
	if !s.unseal(value, sessionAAD, &out) {
		return session{}, false
	}
	now := s.now()
	// A shortened lifetime also applies to cookies issued before.
	expires := time.Unix(out.Expires, 0)
	if limit := time.Unix(out.Issued, 0).Add(s.ttl); limit.Before(expires) {
		expires = limit
	}
	if !now.Before(expires) {
		return session{}, false
	}
	out.Expires = expires.Unix()
	binding, offered := s.bindings[out.Method]
	if !offered || !hmac.Equal(out.Binding, binding) {
		return session{}, false
	}
	if len(out.PackedSubject) > 0 {
		out.Subject, out.PackedSubject = string(out.PackedSubject), nil
	}
	sum := sha256.Sum256([]byte(value))
	out.id = hex.EncodeToString(sum[:])
	return out, true
}

// read returns the session of a request. present tells a request that carried a
// cookie which is no longer valid from one without any.
func (s *sessions) read(r *http.Request) (out session, ok, present bool) {
	for _, cookie := range r.CookiesNamed(cookieName) {
		present = true
		if out, ok = s.open(cookie.Value); ok {
			return out, true, true
		}
	}
	return session{}, false, present
}

// start issues the cookie of a new session for the method and reader named in
// started. secure is set where the browser is known to use HTTPS although the
// request does not tell.
func (s *sessions) start(w http.ResponseWriter, r *http.Request, started session, secure bool) error {
	now := s.now()
	started.Binding, started.Issued, started.Expires = s.bindings[started.Method], now.Unix(), now.Add(s.ttl).Unix()
	sealed, err := s.seal(started, sessionAAD)
	// Only an unusually long subject needs these steps. The name gives way to it
	// first, then the subject is packed, which fits every valid one. The last step
	// only guards the room.
	for _, shorten := range []func(){
		func() { started.User = "" },
		func() { started.PackedSubject, started.Subject = []byte(started.Subject), "" },
		func() { started.PackedSubject = nil },
	} {
		account := started.Subject != "" || len(started.PackedSubject) > 0
		if err != nil || !account || cookieSize(cookieName, sealed) <= sessionRoom {
			break
		}
		shorten()
		sealed, err = s.seal(started, sessionAAD)
	}
	if err != nil {
		return err
	}
	cookie := s.cookie(r, sealed, int(s.ttl/time.Second))
	cookie.Secure = cookie.Secure || secure
	http.SetCookie(w, cookie)
	return nil
}

func (s *sessions) end(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, s.cookie(r, "", -1))
}

// cookie is SameSite=Lax, so that a permanent link followed from elsewhere
// still finds the session, while cross-site posts and subrequests do not.
func (s *sessions) cookie(r *http.Request, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: cookieName, Value: value, Path: cookiePath, MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: usesHTTPS(r) || !loopbackHost(r.Host),
	}
}

// usesHTTPS reports the scheme the browser uses, also behind a TLS proxy.
func usesHTTPS(r *http.Request) bool {
	return r.TLS != nil || forwardedHTTPS(r) || strings.HasPrefix(r.Header.Get("Origin"), "https://")
}

func forwardedHTTPS(r *http.Request) bool {
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

func loopbackHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// plainRemote reports a browser that would drop the Secure cookie: it shows the
// server over plain HTTP under an address which is not loopback. An explicit
// http Origin is the browser's own word, so X-Forwarded-Proto overrides it only
// from a trusted proxy.
func plainRemote(r *http.Request, trustedPeer bool) bool {
	return r.TLS == nil && !(trustedPeer && forwardedHTTPS(r)) && !loopbackHost(r.Host) &&
		strings.HasPrefix(r.Header.Get("Origin"), "http://")
}
