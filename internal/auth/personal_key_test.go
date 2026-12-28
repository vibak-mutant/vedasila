package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

const personalToken = personalkey.Prefix + "fixture"

type fakePersonalKeys struct {
	calls int
	err   error
}

func (f *fakePersonalKeys) Authenticate(_ context.Context, token string) (*personalkey.Principal, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if token != personalToken {
		return nil, personalkey.ErrInvalid
	}
	return &personalkey.Principal{KeyID: "0123456789abcdef", Scopes: []personalkey.Scope{personalkey.ScopeRead}}, nil
}

func TestMiddlewarePersonalKeys(t *testing.T) {
	f := newJWTFixture(t)
	bearer := "Bearer " + f.signRS256(t, f.claims())
	const personalActor = "personal-key:" + "0123456789abcdef"
	for name, tc := range map[string]struct {
		off      bool
		noLegacy bool
		err      error
		keys     []string
		bearer   string
		status   int
		actor    string
		checked  bool
	}{
		"personal key":                {keys: []string{personalToken}, status: 200, actor: personalActor, checked: true},
		"without the shared key":      {noLegacy: true, keys: []string{personalToken}, status: 200, actor: personalActor, checked: true},
		"not valid":                   {keys: []string{personalToken + "x"}, status: 401, checked: true},
		"denied":                      {err: personalkey.ErrDenied, keys: []string{personalToken}, status: 401, checked: true},
		"cannot be checked":           {err: personalkey.ErrUnavailable, keys: []string{personalToken}, status: 503, checked: true},
		"beside a valid bearer":       {keys: []string{personalToken}, bearer: bearer, status: 400},
		"beside an invalid bearer":    {keys: []string{personalToken}, bearer: "Bearer x", status: 400},
		"before the shared key":       {keys: []string{personalToken, testAPIKey}, status: 400},
		"after the shared key":        {keys: []string{testAPIKey, personalToken}, status: 400},
		"twice":                       {keys: []string{personalToken, personalToken}, status: 400},
		"joined to the shared key":    {keys: []string{testAPIKey + ", " + personalToken}, status: 401, checked: true},
		"as a bearer":                 {bearer: "Bearer " + personalToken, status: 401},
		"shared key":                  {keys: []string{testAPIKey}, status: 200, actor: ActorLegacyAPIKey},
		"bearer":                      {bearer: bearer, status: 200, actor: "demo-editor"},
		"bearer beside another key":   {noLegacy: true, keys: []string{"other"}, bearer: bearer, status: 200, actor: "demo-editor"},
		"nothing":                     {status: 401},
		"switched off":                {off: true, keys: []string{personalToken}, status: 401},
		"switched off, valid bearer":  {off: true, noLegacy: true, keys: []string{personalToken}, bearer: bearer, status: 200, actor: "demo-editor"},
		"switched off, shared key on": {off: true, keys: []string{personalToken}, bearer: bearer, status: 401},
	} {
		t.Run(name, func(t *testing.T) {
			a, cfg := f.auth, f.auth.cfg
			defer func() { a.cfg = cfg }()
			keys := &fakePersonalKeys{err: tc.err}
			if !tc.off {
				a.cfg.PersonalKeys = keys
			}
			if tc.noLegacy {
				a.cfg.LegacyAPIKey = ""
			}
			actor, personal := "", false
			handler := a.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				actor = ActorFromContext(r.Context())
				_, personal = personalkey.FromContext(r.Context())
			}))
			r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			for _, key := range tc.keys {
				r.Header.Add("X-Api-Key", key)
			}
			if tc.bearer != "" {
				r.Header.Set("Authorization", tc.bearer)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.status || actor != tc.actor || personal != (tc.actor == personalActor) || (keys.calls == 1) != tc.checked {
				t.Errorf("status %d, actor %q, personal %v, %d checks", w.Code, actor, personal, keys.calls)
			}
			if tc.status == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
				t.Error("no Retry-After")
			}
			if strings.Contains(w.Body.String(), personalkey.Prefix) {
				t.Error("the answer quotes the key")
			}
		})
	}
}
