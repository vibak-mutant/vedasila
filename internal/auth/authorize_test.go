package auth

import (
	"errors"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/vibak-mutant/vedasila/internal/oidctest"
)

func TestAuthorize(t *testing.T) {
	p := oidctest.New(t)
	a, err := New(t.Context(), Config{Enabled: true, Issuer: p.Issuer, JWKSURL: p.Issuer + oidctest.JWKSPath,
		Audience: p.Audience, RequiredScopes: []string{"kb.read", "kb.search"}})
	if err != nil {
		t.Fatal(err)
	}
	p.EditAccessToken = func(c jwt.MapClaims) { c["groups"] = []string{"readers"} }
	claims, err := a.Authorize(p.AccessToken("kb.search openid kb.read"))
	if err != nil || claims.PreferredUsername != p.Name || len(claims.Groups) != 1 {
		t.Errorf("accepted token: %+v %v", claims, err)
	}
	if claims, err := a.Authorize(p.AccessToken("kb.read")); !errors.Is(err, ErrInsufficientScope) || claims != nil {
		t.Errorf("missing scope: %+v %v", claims, err)
	}
	p.EditAccessToken = func(c jwt.MapClaims) { c["aud"] = "https://other.example.org" }
	if claims, err := a.Authorize(p.AccessToken("kb.read kb.search")); err == nil || errors.Is(err, ErrInsufficientScope) || claims != nil {
		t.Errorf("another audience: %+v %v", claims, err)
	}
	for _, raw := range []string{"", "opaque"} {
		if _, err := a.Authorize(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	off, err := New(t.Context(), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := off.Authorize(""); err == nil {
		t.Error("accepted a token without OAuth")
	}
}
