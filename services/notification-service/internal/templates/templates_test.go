package templates

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/domain"
)

// The embedded copy must be the reviewed contract, byte for byte.
func TestCopyMatchesContract(t *testing.T) {
	want, err := os.ReadFile("../../../../contracts/i18n/messages.v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, want) {
		t.Fatal("internal/templates/messages.v1.json differs from contracts/i18n/messages.v1.json: " +
			"cp contracts/i18n/messages.v1.json services/notification-service/internal/templates/")
	}
}

func TestLoad(t *testing.T) {
	s, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range domain.Triggers {
		for _, lang := range []string{"fa", "prs", "ps", "en"} {
			if txt, ok := s.Text(tr.Template, lang); !ok || txt == "" {
				t.Errorf("%s/%s", tr.Template, lang)
			}
		}
	}
	if txt, _ := s.Text(domain.TplRefundCompleted, "ps"); !strings.Contains(txt, "{amount}") {
		t.Errorf("ps refund text: %q", txt)
	}
}

func TestParseRejects(t *testing.T) {
	ok := `{"currency":"IRR","languages":["fa","prs","ps","en"],"sms":{`
	var all []string
	for _, tr := range domain.Triggers {
		all = append(all, `"`+string(tr.Template)+`":{"fa":"{order_no}","prs":"{order_no}","ps":"{order_no}","en":"{order_no}"}`)
	}
	if _, err := parse([]byte(ok + strings.Join(all, ",") + `}}`)); err != nil {
		t.Fatalf("valid file refused: %v", err)
	}
	for name, body := range map[string]string{
		"not json":            `{`,
		"no currency":         strings.Replace(ok, `"currency":"IRR",`, ``, 1) + strings.Join(all, ",") + `}}`,
		"unknown currency":    strings.Replace(ok, `"IRR"`, `"XXX"`, 1) + strings.Join(all, ",") + `}}`,
		"no languages":        strings.Replace(ok, `"fa","prs","ps","en"`, ``, 1) + strings.Join(all, ",") + `}}`,
		"template missing":    ok + `}}`,
		"language missing":    ok + strings.Replace(strings.Join(all, ","), `"ps":"{order_no}",`, ``, 1) + `}}`,
		"placeholder differs": ok + strings.Replace(strings.Join(all, ","), `"en":"{order_no}"`, `"en":"{order}"`, 1) + `}}`,
	} {
		if _, err := parse([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Another deployment brings its own file: its languages, its currency.
func TestLoadOtherDeployment(t *testing.T) {
	var all []string
	for _, tr := range domain.Triggers {
		all = append(all, `"`+string(tr.Template)+`":{"fr":"Payé {amount} EUR, commande {order_ref}","en":"Paid {amount} EUR, order {order_ref}"}`)
	}
	path := filepath.Join(t.TempDir(), "messages.json")
	body := `{"currency":"EUR","languages":["fr","en"],"sms":{` + strings.Join(all, ",") + `}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Load(path)
	if err != nil || s.Currency != "EUR" {
		t.Fatalf("%+v %v", s.Currency, err)
	}
	if txt, ok := s.Text(domain.TplPaymentSucceeded, "fr"); !ok || !strings.Contains(txt, "{amount} EUR") {
		t.Errorf("fr text %q", txt)
	}
	if s.CheckLanguages([]string{"fr"}) != nil || s.CheckLanguages([]string{"fa"}) == nil {
		t.Error("SMS_LANGUAGES must be checked against the file's languages")
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
	if iran, _ := Load(""); iran.Currency != "IRR" || iran.CheckLanguages([]string{"en"}) != nil {
		t.Errorf("built-in Iran file: %s", iran.Currency)
	}
}

// The Arika deployment profile's texts must load (infrastructure/deploy/arika).
func TestArikaProfileTexts(t *testing.T) {
	s, err := Load("../../../../infrastructure/deploy/arika/messages.json")
	if err != nil || s.Currency != "EUR" || s.CheckLanguages([]string{"en", "fr"}) != nil {
		t.Fatalf("%v %v", s.Currency, err)
	}
}
