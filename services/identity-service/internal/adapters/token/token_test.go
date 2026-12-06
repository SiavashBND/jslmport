package token

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/auth"
)

func TestSignVerifyAndJWKS(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	old, _ := rsa.GenerateKey(rand.Reader, 2048)
	s, err := NewSigner(key, "iss", "aud", 15*time.Minute, &old.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	u := domain.User{ID: uuid.New()}
	sid := uuid.New()
	tok, err := s.IssueAccess(u, sid, []string{"customer"})
	if err != nil || tok.ExpiresIn != 15*time.Minute {
		t.Fatal(err)
	}
	v := &auth.Verifier{Keys: s.KeySet(), Issuer: "iss", Audience: "aud"}
	c, err := v.Verify(context.Background(), tok.Token)
	if err != nil || c.UserID() != u.ID.String() || c.SessionID != sid.String() || !c.HasRole("customer") || c.Type != auth.TypeAccess {
		t.Fatalf("%v %+v", err, c)
	}
	if len(s.JWKS().Keys) != 2 || s.JWKS().Keys[0].Kid != s.KID() {
		t.Fatal("jwks")
	}
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	if _, err := NewSigner(small, "i", "a", time.Minute); err == nil {
		t.Fatal("1024-bit key accepted")
	}
}

func TestLoadKeys(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	dir := t.TempDir()
	p8, _ := x509.MarshalPKCS8PrivateKey(key)
	priv := filepath.Join(dir, "k.pem")
	_ = os.WriteFile(priv, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8}), 0o600)
	pub := filepath.Join(dir, "p.pem")
	pk, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	_ = os.WriteFile(pub, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pk}), 0o600)
	if k, err := LoadPrivateKey(priv); err != nil || k.N.Cmp(key.N) != 0 {
		t.Fatal(err)
	}
	if k, err := LoadPublicKey(pub); err != nil || k.N.Cmp(key.N) != 0 {
		t.Fatal(err)
	}
	if _, err := LoadPrivateKey(pub); err == nil {
		t.Fatal("public key accepted as private")
	}
}

func TestIssueService(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	s, err := NewSigner(key, "iss", "aud", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := s.IssueService("seed", []string{"catalog:write"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c, err := (&auth.Verifier{Keys: s.KeySet(), Issuer: "iss", Audience: "aud"}).Verify(context.Background(), raw)
	if err != nil || c.Type != auth.TypeService || !c.HasScope("catalog:write") || c.Subject != "svc:seed" {
		t.Fatalf("claims %+v err %v", c, err)
	}
	for _, bad := range []struct {
		sub    string
		scopes []string
		ttl    time.Duration
	}{{"", []string{"x"}, time.Hour}, {"a", nil, time.Hour}, {"a", []string{"x"}, 48 * time.Hour}} {
		if _, err := s.IssueService(bad.sub, bad.scopes, bad.ttl); err == nil {
			t.Errorf("expected error for %+v", bad)
		}
	}
}
