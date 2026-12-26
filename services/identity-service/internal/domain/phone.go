// Package domain contains identity's entities and rules. No HTTP/DB here.
package domain

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

var (
	ErrInvalidPhone        = errors.New("invalid mobile number")
	ErrCountryNotSupported = errors.New("country not supported")
)

// Phone is a normalized mobile number.
type Phone struct {
	E164    string // +989121234567
	Country string // ISO 3166-1 alpha-2
}

// Mobile number plans of supported countries.
var mobilePlans = []struct {
	country string
	re      *regexp.Regexp
}{
	{"IR", regexp.MustCompile(`^\+989\d{9}$`)},
	{"AF", regexp.MustCompile(`^\+937\d{8}$`)},
	{"FR", regexp.MustCompile(`^\+33[67]\d{8}$`)}, // mobile only; allowed only where ALLOWED_PHONE_COUNTRIES lists FR (Arika)
}

var persianDigits = strings.NewReplacer(
	"۰", "0", "۱", "1", "۲", "2", "۳", "3", "۴", "4", "۵", "5", "۶", "6", "۷", "7", "۸", "8", "۹", "9",
	"٠", "0", "١", "1", "٢", "2", "٣", "3", "٤", "4", "٥", "5", "٦", "6", "٧", "7", "٨", "8", "٩", "9",
)

// NormalizePhone accepts E.164, 00-prefixed international and Iranian local
// (09xxxxxxxxx) formats, Persian/Arabic digits and common separators, and
// returns the E.164 mobile number if its country is allowed.
func NormalizePhone(raw string, allowed []string) (Phone, error) {
	s := persianDigits.Replace(strings.TrimSpace(raw))
	s = strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-', '(', ')', '.', '‌':
			return -1
		}
		return r
	}, s)
	switch {
	case strings.HasPrefix(s, "00"):
		s = "+" + s[2:]
	case strings.HasPrefix(s, "09") && len(s) == 11:
		s = "+98" + s[1:]
	}
	for _, p := range mobilePlans {
		if p.re.MatchString(s) {
			if !slices.Contains(allowed, p.country) {
				return Phone{}, ErrCountryNotSupported
			}
			return Phone{E164: s, Country: p.country}, nil
		}
	}
	return Phone{}, ErrInvalidPhone
}
