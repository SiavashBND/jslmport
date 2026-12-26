package domain

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestNormalizePhone(t *testing.T) {
	both := []string{"IR", "AF"}
	tests := []struct {
		in, want, country string
		allowed           []string
		err               error
	}{
		{"+989121234567", "+989121234567", "IR", both, nil},
		{"09121234567", "+989121234567", "IR", both, nil},
		{"۰۹۱۲ ۱۲۳ ۴۵۶۷", "+989121234567", "IR", both, nil},
		{"00989121234567", "+989121234567", "IR", both, nil},
		{"+98 (912) 123-4567", "+989121234567", "IR", both, nil},
		{"+93791234567", "+93791234567", "AF", both, nil},
		{"+93791234567", "", "", []string{"IR"}, ErrCountryNotSupported},
		{"+982112345678", "", "", both, ErrInvalidPhone}, // landline
		{"+98912123456", "", "", both, ErrInvalidPhone},  // short
		{"+14155550100", "", "", both, ErrInvalidPhone},
		{"+33612345678", "", "", both, ErrCountryNotSupported}, // French mobile: not allowed in Iran's list
		{"+33612345678", "+33612345678", "FR", []string{"FR", "AF"}, nil},
		{"+33 7 12 34 56 78", "+33712345678", "FR", []string{"FR", "AF"}, nil},
		{"+33112345678", "", "", []string{"FR", "AF"}, ErrInvalidPhone}, // French landline
		{"abc", "", "", both, ErrInvalidPhone},
		{"", "", "", both, ErrInvalidPhone},
	}
	for _, tt := range tests {
		p, err := NormalizePhone(tt.in, tt.allowed)
		if !errors.Is(err, tt.err) || p.E164 != tt.want || p.Country != tt.country {
			t.Errorf("%q: got %+v,%v want %s,%s,%v", tt.in, p, err, tt.want, tt.country, tt.err)
		}
	}
}

func TestOTP(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		c, err := GenerateOTP(6)
		if err != nil || len(c) != 6 || strings.Trim(c, "0123456789") != "" {
			t.Fatalf("bad code %q %v", c, err)
		}
		seen[c] = true
	}
	if len(seen) < 45 {
		t.Fatal("codes not random")
	}
	h := HashOTP([]byte("pepper"), "+989121234567", "123456")
	if h != HashOTP([]byte("pepper"), "+989121234567", "123456") ||
		h == HashOTP([]byte("other"), "+989121234567", "123456") ||
		h == HashOTP([]byte("pepper"), "+989121234568", "123456") || strings.Contains(h, "123456") {
		t.Fatal("hash must be deterministic, peppered and bound to the phone")
	}
}

func TestRefreshToken(t *testing.T) {
	p1, h1, _ := NewRefreshToken()
	p2, h2, _ := NewRefreshToken()
	if p1 == p2 || h1 == h2 || HashRefreshToken(p1) != h1 || len(p1) < 40 {
		t.Fatal("bad refresh tokens")
	}
}

func TestDeviceValidate(t *testing.T) {
	if (DeviceInput{DeviceID: "d", Platform: "android"}).Validate() != nil {
		t.Fatal("valid device rejected")
	}
	for _, d := range []DeviceInput{{Platform: "android"}, {DeviceID: "d", Platform: "symbian"}, {DeviceID: strings.Repeat("x", 129), Platform: "web"}} {
		if d.Validate() == nil {
			t.Errorf("%+v accepted", d)
		}
	}
}

func TestProfileAndAddress(t *testing.T) {
	p := DefaultProfile(uuid.New(), "AF")
	if p.Language != "prs" || !p.NotificationPrefs.SMS {
		t.Fatal("default profile")
	}
	for _, l := range []string{"fa", "prs", "ps", "en"} {
		q := Profile{Language: l}
		if q.Normalize() != nil {
			t.Errorf("language %s rejected", l)
		}
	}
	p.Language = "de"
	p.FullName = strings.Repeat("ع", 201)
	var fe FieldErrors
	if err := p.Normalize(); !errors.As(err, &fe) || fe["language"] == "" || fe["full_name"] == "" {
		t.Fatalf("got %v", err)
	}
	a := Address{CountryCode: "IR", City: " تهران ", Line1: "خیابان آزادی"}
	if err := a.Normalize(); err != nil || a.City != "تهران" {
		t.Fatalf("address: %v %q", err, a.City)
	}
	a = Address{CountryCode: "US"}
	if err := a.Normalize(); !errors.As(err, &fe) || len(fe) != 3 {
		t.Fatalf("got %v", err)
	}
}

func TestUserAndSessionState(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Minute)
	cases := []struct {
		name string
		s    Session
		want bool
	}{
		{"active", Session{ExpiresAt: now.Add(time.Hour)}, true},
		{"expired", Session{ExpiresAt: past}, false},
		{"revoked", Session{ExpiresAt: now.Add(time.Hour), RevokedAt: &past}, false},
	}
	for _, c := range cases {
		if got := c.s.Active(now); got != c.want {
			t.Errorf("%s: Active=%v want %v", c.name, got, c.want)
		}
	}
	if !(User{Status: UserBlocked}).Blocked() || (User{Status: UserActive}).Blocked() {
		t.Fatal("Blocked() wrong")
	}
}

func TestFieldValidationLimits(t *testing.T) {
	p := Profile{FullName: strings.Repeat("ن", 201), Language: "de"}
	err := p.Normalize()
	var fe FieldErrors
	if !errors.As(err, &fe) || len(fe) != 2 || fe.Error() == "" {
		t.Fatalf("profile errors = %v", err)
	}
	a := Address{
		CountryCode: "IR", City: "Kabul", Line1: "x",
		Label: strings.Repeat("a", 65), Province: strings.Repeat("a", 101), PostalCode: strings.Repeat("1", 21),
	}
	if err := a.Normalize(); !errors.As(err, &fe) || len(fe) != 3 {
		t.Fatalf("address errors = %v", err)
	}
	for _, n := range []int{1, 4, 8} {
		code, err := GenerateOTP(n)
		if err != nil || len(code) != n {
			t.Fatalf("GenerateOTP(%d) = %q, %v", n, code, err)
		}
	}
}
