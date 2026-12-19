// Package templates holds the SMS texts in fa / prs / ps / en.
//
// messages.v1.json is a copy of contracts/i18n/messages.v1.json (the single
// source, reviewed by people); a test fails when the two differ. After
// editing the contract: cp contracts/i18n/messages.v1.json services/notification-service/internal/templates/
package templates

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/domain"
)

//go:embed messages.v1.json
var raw []byte

// Set maps template → language → text.
type Set map[domain.Template]map[string]string

var placeholder = regexp.MustCompile(`\{([a-z_]+)\}`)

// Load parses the embedded file and checks that every template the service
// sends exists in every language with the same placeholders.
func Load() (Set, error) { return parse(raw) }

func parse(b []byte) (Set, error) {
	var f struct {
		Languages []string                     `json:"languages"`
		SMS       map[string]map[string]string `json:"sms"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("templates: %w", err)
	}
	set := Set{}
	for _, tr := range domain.Triggers {
		texts, ok := f.SMS[string(tr.Template)]
		if !ok {
			return nil, fmt.Errorf("templates: %s missing", tr.Template)
		}
		var want []string
		set[tr.Template] = map[string]string{}
		for _, lang := range []string{"fa", "prs", "ps", "en"} {
			text := texts[lang]
			if text == "" || !slices.Contains(f.Languages, lang) {
				return nil, fmt.Errorf("templates: %s has no %s text", tr.Template, lang)
			}
			var got []string
			for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
				got = append(got, m[1])
			}
			slices.Sort(got)
			if want == nil {
				want = got
			} else if !slices.Equal(got, want) {
				return nil, fmt.Errorf("templates: %s/%s placeholders %v differ from %v", tr.Template, lang, got, want)
			}
			set[tr.Template][lang] = text
		}
	}
	return set, nil
}

// Text returns the template in lang (always present after Load).
func (s Set) Text(t domain.Template, lang string) (string, bool) {
	v, ok := s[t][lang]
	return v, ok
}
