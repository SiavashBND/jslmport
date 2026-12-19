package templates

import (
	"bytes"
	"os"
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
	s, err := Load()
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
	ok := `{"languages":["fa","prs","ps","en"],"sms":{`
	var all []string
	for _, tr := range domain.Triggers {
		all = append(all, `"`+string(tr.Template)+`":{"fa":"{order_no}","prs":"{order_no}","ps":"{order_no}","en":"{order_no}"}`)
	}
	if _, err := parse([]byte(ok + strings.Join(all, ",") + `}}`)); err != nil {
		t.Fatalf("valid file refused: %v", err)
	}
	for name, body := range map[string]string{
		"not json":            `{`,
		"template missing":    ok + `}}`,
		"language missing":    ok + strings.Replace(strings.Join(all, ","), `"ps":"{order_no}",`, ``, 1) + `}}`,
		"placeholder differs": ok + strings.Replace(strings.Join(all, ","), `"en":"{order_no}"`, `"en":"{order}"`, 1) + `}}`,
	} {
		if _, err := parse([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
