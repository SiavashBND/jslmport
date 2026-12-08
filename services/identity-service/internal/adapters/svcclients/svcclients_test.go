package svcclients

import (
	"fmt"
	"strings"
	"testing"
)

func TestAuthenticate(t *testing.T) {
	secret := strings.Repeat("s", 40)
	r, err := Parse(fmt.Appendf(nil, `{"clients":[{"id":"order-service","secret_sha256":%q,"scopes":["pricing:consume","pricing:read"]}]}`, HashSecret(secret)))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, id, secret string
		req              []string
		ok               bool
		n                int
	}{
		{"all scopes", "order-service", secret, nil, true, 2},
		{"subset", "order-service", secret, []string{"pricing:read"}, true, 1},
		{"scope not allowed", "order-service", secret, []string{"admin"}, false, 0},
		{"wrong secret", "order-service", strings.Repeat("x", 40), nil, false, 0},
		{"unknown id", "nobody", secret, nil, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, ok := r.Authenticate(c.id, c.secret, c.req)
			if ok != c.ok || len(s) != c.n {
				t.Fatalf("got %v %v", s, ok)
			}
		})
	}
	var nilReg *Registry
	if _, ok := nilReg.Authenticate("order-service", secret, nil); ok {
		t.Fatal("nil registry must refuse")
	}
}

func TestParseRejectsBadFiles(t *testing.T) {
	for _, b := range []string{
		`{`,
		`{"clients":[{"id":"","secret_sha256":"00","scopes":["a"]}]}`,
		`{"clients":[{"id":"a","secret_sha256":"zz","scopes":["a"]}]}`,
		`{"clients":[{"id":"a","secret_sha256":"` + HashSecret("x") + `","scopes":[]}]}`,
		`{"clients":[{"id":"a","secret_sha256":"` + HashSecret("x") + `","scopes":["a"]},{"id":"a","secret_sha256":"` + HashSecret("x") + `","scopes":["a"]}]}`,
	} {
		if _, err := Parse([]byte(b)); err == nil {
			t.Errorf("expected error for %s", b)
		}
	}
}
