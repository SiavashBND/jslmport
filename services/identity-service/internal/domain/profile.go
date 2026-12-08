package domain

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Languages supported by the apps and message templates.
// fa = Persian, prs = Dari, ps = Pashto (texts pending native review), en = English.
var Languages = map[string]bool{"fa": true, "prs": true, "ps": true, "en": true}

// MaxAddresses per user.
const MaxAddresses = 20

type NotificationPrefs struct {
	SMS  bool `json:"sms"`
	Push bool `json:"push"`
}

type Profile struct {
	UserID            uuid.UUID
	FullName          string
	Language          string
	NotificationPrefs NotificationPrefs
}

// DefaultProfile is created on registration.
func DefaultProfile(userID uuid.UUID, country string) Profile {
	lang := "fa"
	if country == "AF" {
		lang = "prs"
	}
	return Profile{UserID: userID, Language: lang, NotificationPrefs: NotificationPrefs{SMS: true, Push: true}}
}

// FieldErrors maps field name to problem.
type FieldErrors map[string]string

func (f FieldErrors) Error() string { return "invalid fields" }

func (p *Profile) Normalize() error {
	p.FullName = strings.TrimSpace(p.FullName)
	errs := FieldErrors{}
	if utf8.RuneCountInString(p.FullName) > 200 {
		errs["full_name"] = "at most 200 characters"
	}
	if !Languages[p.Language] {
		errs["language"] = "must be one of fa, prs, ps, en"
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

type Address struct {
	ID          uuid.UUID
	UserID      uuid.UUID
	Label       string
	CountryCode string
	Province    string
	City        string
	Line1       string
	PostalCode  string
	CreatedAt   time.Time
}

var ErrTooManyAddresses = errors.New("too many addresses")

func (a *Address) Normalize() error {
	for _, f := range []*string{&a.Label, &a.Province, &a.City, &a.Line1, &a.PostalCode} {
		*f = strings.TrimSpace(*f)
	}
	errs := FieldErrors{}
	if a.CountryCode != "IR" && a.CountryCode != "AF" {
		errs["country_code"] = "must be IR or AF"
	}
	if a.City == "" || utf8.RuneCountInString(a.City) > 100 {
		errs["city"] = "required, at most 100 characters"
	}
	if a.Line1 == "" || utf8.RuneCountInString(a.Line1) > 300 {
		errs["line1"] = "required, at most 300 characters"
	}
	if utf8.RuneCountInString(a.Label) > 64 {
		errs["label"] = "at most 64 characters"
	}
	if utf8.RuneCountInString(a.Province) > 100 {
		errs["province"] = "at most 100 characters"
	}
	if len(a.PostalCode) > 20 {
		errs["postal_code"] = "at most 20 characters"
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}
