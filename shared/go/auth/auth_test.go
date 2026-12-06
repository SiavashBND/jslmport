package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

func sign(t *testing.T, key *rsa.PrivateKey, kid string, c Claims, method jwt.SigningMethod) string {
	t.Helper()
	tok := jwt.NewWithClaims(method, c)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func claims(typ string, exp time.Duration) Claims {
	now := time.Now()
	return Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: "iss", Subject: "user-1", Audience: jwt.ClaimStrings{"aud"},
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(exp)),
		},
		Type: typ, SessionID: "s1", Roles: []string{"customer"}, Scope: []string{"admin"},
	}
}

func TestVerifier(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	kid := Thumbprint(&key.PublicKey)
	v := &Verifier{Keys: StaticKeySet{kid: &key.PublicKey}, Issuer: "iss", Audience: "aud"}
	ctx := context.Background()

	c, err := v.Verify(ctx, sign(t, key, kid, claims(TypeAccess, time.Minute), jwt.SigningMethodRS256))
	if err != nil || c.UserID() != "user-1" || !c.HasRole("customer") || c.SessionID != "s1" {
		t.Fatalf("valid token rejected: %v %+v", err, c)
	}
	bad := map[string]string{
		"expired":     sign(t, key, kid, claims(TypeAccess, -time.Hour), jwt.SigningMethodRS256),
		"wrong key":   sign(t, other, kid, claims(TypeAccess, time.Minute), jwt.SigningMethodRS256),
		"wrong alg":   sign(t, key, kid, claims(TypeAccess, time.Minute), jwt.SigningMethodRS512),
		"bad type":    sign(t, key, kid, claims("refresh", time.Minute), jwt.SigningMethodRS256),
		"unknown kid": sign(t, key, "nope", claims(TypeAccess, time.Minute), jwt.SigningMethodRS256),
	}
	wrongAud := claims(TypeAccess, time.Minute)
	wrongAud.Audience = jwt.ClaimStrings{"other"}
	bad["wrong aud"] = sign(t, key, kid, wrongAud, jwt.SigningMethodRS256)
	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, claims(TypeAccess, time.Minute))
	hs.Header["kid"] = kid
	bad["hs256"], _ = hs.SignedString([]byte("secret"))
	for name, tok := range bad {
		if _, err := v.Verify(ctx, tok); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRemoteKeySetAndMiddleware(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	kid := Thumbprint(&key.PublicKey)
	var fetches atomic.Int32
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		_ = json.NewEncoder(w).Encode(JWKSet{Keys: []JWK{PublicJWK(kid, &key.PublicKey)}})
	}))
	defer jwks.Close()
	v := &Verifier{Keys: &RemoteKeySet{URL: jwks.URL}, Issuer: "iss", Audience: "aud"}

	var gotUser string
	h := Middleware(v, func(_ context.Context, c *Claims) (bool, error) { return c.SessionID == "revoked", nil })(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotUser = reqctx.UserID(r.Context()) }))

	call := func(tok string) int {
		r := httptest.NewRequest("GET", "/", nil)
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	good := sign(t, key, kid, claims(TypeAccess, time.Minute), jwt.SigningMethodRS256)
	if call(good) != 200 || gotUser != "user-1" {
		t.Fatalf("good token: user=%q", gotUser)
	}
	call(good)
	if fetches.Load() != 1 {
		t.Fatalf("jwks fetched %d times, want cached", fetches.Load())
	}
	if call("") != 401 {
		t.Fatal("missing token accepted")
	}
	rc := claims(TypeAccess, time.Minute)
	rc.SessionID = "revoked"
	if call(sign(t, key, kid, rc, jwt.SigningMethodRS256)) != 401 {
		t.Fatal("revoked session accepted")
	}
	if call(sign(t, key, kid, claims(TypeService, time.Minute), jwt.SigningMethodRS256)) != 401 {
		t.Fatal("service token accepted on user endpoint")
	}
}

func TestRequireScope(t *testing.T) {
	h := RequireScope("admin")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for _, tc := range []struct {
		c    *Claims
		want int
	}{
		{nil, 403},
		{&Claims{Type: TypeAccess, Scope: []string{"admin"}}, 403},
		{&Claims{Type: TypeService, Scope: []string{"read"}}, 403},
		{&Claims{Type: TypeService, Scope: []string{"admin"}}, 200},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if tc.c != nil {
			r = r.WithContext(WithClaims(r.Context(), tc.c))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%+v: got %d want %d", tc.c, w.Code, tc.want)
		}
	}
}
