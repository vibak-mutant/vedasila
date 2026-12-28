package webui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

// formerSession is what releases before the packed subject keep in the cookie.
type formerSession struct {
	Method  string `json:"m"`
	Subject string `json:"s,omitempty"`
	Expires int64  `json:"exp"`
}

// The longest subjects keep the account, whatever the encoding of the cookie
// makes of their characters. Former releases read the session as well, at worst
// without the account.
func TestSessionKeepsEverySubject(t *testing.T) {
	s, _, _ := newKeySite(t)
	h := s.handler.Load()
	subjects := map[string]string{
		"short":            "reader",
		"only <":           strings.Repeat("<", 255),
		"only &":           strings.Repeat("&", 255),
		"only quotes":      strings.Repeat(`"`, 255),
		"only backslashes": strings.Repeat(`\`, 255),
	}
	for escapes := range 60 { // across each step of shortening
		subjects[fmt.Sprintf("%d of 255 escaped", escapes)] = strings.Repeat("<", escapes) + strings.Repeat("s", 255-escapes)
	}
	plain, compact := 0, 0
	for name, subject := range subjects {
		if !personalkey.ValidSubject(subject) {
			t.Fatalf("%s: not a valid subject", name)
		}
		w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, cookiePath, nil)
		if err := h.sessions.start(w, r, session{Method: methodOIDC, User: "ada", Subject: subject}, false); err != nil {
			t.Fatal(err)
		}
		cookie := w.Result().Cookies()[0]
		if size := cookieSize(cookie.Name, cookie.Value); size > sessionRoom {
			t.Errorf("%s: %d bytes", name, size)
		}
		if got, ok := h.sessions.open(cookie.Value); !ok || got.Subject != subject {
			t.Errorf("%s: opened %t, account kept %t", name, ok, got.Subject == subject)
		}
		var former formerSession
		if !h.sessions.unseal(cookie.Value, sessionAAD, &former) || former.Method != methodOIDC || former.Expires == 0 {
			t.Errorf("%s: the former release does not read the session", name)
		}
		switch former.Subject {
		case subject:
			plain++
		case "":
			compact++
		default:
			t.Errorf("%s: the former release reads another account", name)
		}
	}
	if plain == 0 || compact == 0 {
		t.Errorf("the account was kept plain %d times and compact %d times, want both", plain, compact)
	}
}
