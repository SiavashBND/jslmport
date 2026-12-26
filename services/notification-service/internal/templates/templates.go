// Package templates holds the SMS texts. The built-in file is Iran's
// (fa / prs / ps / en, amounts in toman); another deployment points
// MESSAGES_FILE at its own file with its own languages and currency.
//
// messages.v1.json is a copy of contracts/i18n/messages.v1.json (the single
// source, reviewed by people); a test fails when the two differ. After
// editing the contract: cp contracts/i18n/messages.v1.json services/notification-service/internal/templates/
package templates

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

//go:embed messages.v1.json
var raw []byte

// Set is one deployment's texts: template → language → text, the languages
// every template has, and the currency amounts are shown in ("toman" in Iran's texts).
type Set struct {
	Texts     map[domain.Template]map[string]string
	Languages []string
	Currency  string
}

var placeholder = regexp.MustCompile(`\{([a-z_]+)\}`)

// Load reads path (empty: the built-in Iran file) and checks that every
// template the service sends exists in every language with the same placeholders.
func Load(path string) (Set, error) {
	if path == "" {
		return parse(raw)
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: path is the operator's MESSAGES_FILE setting, not user input
	if err != nil {
		return Set{}, fmt.Errorf("templates: %w", err)
	}
	return parse(b)
}

func parse(b []byte) (Set, error) {
	var f struct {
		Currency  string                       `json:"currency"`
		Languages []string                     `json:"languages"`
		SMS       map[string]map[string]string `json:"sms"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return Set{}, fmt.Errorf("templates: %w", err)
	}
	if _, err := money.Exponent(f.Currency); err != nil {
		return Set{}, fmt.Errorf("templates: currency: %w", err)
	}
	if len(f.Languages) == 0 {
		return Set{}, errors.New("templates: no languages")
	}
	set := Set{Texts: map[domain.Template]map[string]string{}, Languages: f.Languages, Currency: f.Currency}
	for _, tr := range domain.Triggers {
		texts, ok := f.SMS[string(tr.Template)]
		if !ok {
			return Set{}, fmt.Errorf("templates: %s missing", tr.Template)
		}
		var want []string
		set.Texts[tr.Template] = map[string]string{}
		for _, lang := range f.Languages {
			text := texts[lang]
			if text == "" {
				return Set{}, fmt.Errorf("templates: %s has no %s text", tr.Template, lang)
			}
			var got []string
			for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
				got = append(got, m[1])
			}
			slices.Sort(got)
			if want == nil {
				want = got
			} else if !slices.Equal(got, want) {
				return Set{}, fmt.Errorf("templates: %s/%s placeholders %v differ from %v", tr.Template, lang, got, want)
			}
			set.Texts[tr.Template][lang] = text
		}
	}
	return set, nil
}

// Text returns the template in lang (always present after Load).
func (s Set) Text(t domain.Template, lang string) (string, bool) {
	v, ok := s.Texts[t][lang]
	return v, ok
}

// CheckLanguages fails when a language SMS should go out in has no texts.
func (s Set) CheckLanguages(langs []string) error {
	for _, l := range langs {
		if !slices.Contains(s.Languages, l) {
			return fmt.Errorf("SMS_LANGUAGES: %q is not in the messages file (%v)", l, s.Languages)
		}
	}
	return nil
}
