// Package domain holds catalog entities and rules. No HTTP or DB code here.
package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Category struct {
	ID       uuid.UUID
	Slug     string
	Names    Names
	ParentID *uuid.UUID
}

// Names is the localized name of an entity: Persian, Dari, Pashto, English.
// Pashto is optional until every text has been reviewed by a native speaker;
// clients fall back to Dari when it is empty.
type Names struct {
	FA  string
	PRS string
	PS  string
	EN  string
}

type Operator struct {
	ID             uuid.UUID
	Code           string
	Name           string
	CountryCode    string
	MSISDNPrefixes []string // E.164 prefixes such as +9379
	LogoURL        string
	Active         bool
	CreatedAt      time.Time
}

var (
	ErrInvalidMSISDN       = errors.New("invalid mobile number")
	ErrOperatorNotDetected = errors.New("operator not detected")
)

var afMobile = regexp.MustCompile(`^\+937\d{8}$`)

var localDigits = strings.NewReplacer(
	"۰", "0", "۱", "1", "۲", "2", "۳", "3", "۴", "4", "۵", "5", "۶", "6", "۷", "7", "۸", "8", "۹", "9",
	"٠", "0", "١", "1", "٢", "2", "٣", "3", "٤", "4", "٥", "5", "٦", "6", "٧", "7", "٨", "8", "٩", "9",
)

// NormalizeMSISDN returns an Afghan mobile number in E.164. It accepts E.164,
// 0093…, national 07XXXXXXXX, Persian/Arabic digits and common separators.
// Only Afghan numbers are top-up recipients in the MVP.
func NormalizeMSISDN(raw string) (string, error) {
	s := localDigits.Replace(strings.TrimSpace(raw))
	s = strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-', '(', ')', '.', '‌':
			return -1
		}
		return r
	}, s)
	switch {
	case strings.HasPrefix(s, "0093"):
		s = "+" + s[2:]
	case strings.HasPrefix(s, "07") && len(s) == 10:
		s = "+93" + s[1:]
	case strings.HasPrefix(s, "93") && len(s) == 11:
		s = "+" + s
	}
	if !afMobile.MatchString(s) {
		return "", ErrInvalidMSISDN
	}
	return s, nil
}

// DetectOperator returns the active operator whose prefix is the longest
// match for msisdn (already normalized). Inactive operators never match, so
// an operator can be switched off without changing its prefixes.
func DetectOperator(ops []Operator, msisdn string) (Operator, error) {
	best, bestLen := -1, 0
	for i, op := range ops {
		if !op.Active {
			continue
		}
		for _, p := range op.MSISDNPrefixes {
			if len(p) > bestLen && strings.HasPrefix(msisdn, p) {
				best, bestLen = i, len(p)
			}
		}
	}
	if best < 0 {
		return Operator{}, ErrOperatorNotDetected
	}
	return ops[best], nil
}

// CountryCurrency is the currency in which an operator's products are
// denominated (face value).
var CountryCurrency = map[string]string{"AF": "AFN", "IR": "IRR"}
