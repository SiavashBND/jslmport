package domain

import (
	"errors"
	"strings"
	"testing"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

func TestNormalizeMSISDN(t *testing.T) {
	cases := []struct {
		in, want string
		err      error
	}{
		{"+93791234567", "+93791234567", nil},
		{"0093 79 123 4567", "+93791234567", nil},
		{"0791234567", "+93791234567", nil},
		{"93791234567", "+93791234567", nil},
		{"۰۷۹۱۲۳۴۵۶۷", "+93791234567", nil},
		{"079-123-4567", "+93791234567", nil},
		{"+989121234567", "", ErrInvalidMSISDN}, // Iranian numbers are not recipients
		{"+9320123456", "", ErrInvalidMSISDN},   // Afghan landline
		{"0791234", "", ErrInvalidMSISDN},
		{"", "", ErrInvalidMSISDN},
	}
	for _, c := range cases {
		got, err := NormalizeMSISDN(c.in)
		if got != c.want || !errors.Is(err, c.err) {
			t.Errorf("NormalizeMSISDN(%q) = %q, %v; want %q, %v", c.in, got, err, c.want, c.err)
		}
	}
}

func TestDetectOperator(t *testing.T) {
	ops := []Operator{
		{Code: "ROSHAN", MSISDNPrefixes: []string{"+9379", "+9372"}, Active: true},
		{Code: "AWCC", MSISDNPrefixes: []string{"+9370", "+9371"}, Active: true},
		// A more specific prefix wins over a shorter one.
		{Code: "SPECIAL", MSISDNPrefixes: []string{"+93799"}, Active: true},
		{Code: "OFF", MSISDNPrefixes: []string{"+9374"}, Active: false},
	}
	cases := map[string]string{
		"+93791234567": "ROSHAN",
		"+93721234567": "ROSHAN",
		"+93701234567": "AWCC",
		"+93799234567": "SPECIAL",
		"+93741234567": "", // inactive operator
		"+93751234567": "",
	}
	for msisdn, want := range cases {
		op, err := DetectOperator(ops, msisdn)
		if want == "" {
			if !errors.Is(err, ErrOperatorNotDetected) {
				t.Errorf("%s: want not detected, got %s", msisdn, op.Code)
			}
			continue
		}
		if err != nil || op.Code != want {
			t.Errorf("%s: got %q, %v; want %s", msisdn, op.Code, err, want)
		}
	}
}

func ptr(i int) *int { return &i }

func validProduct() Product {
	return Product{
		Code: "ROSHAN-DATA-1GB", Type: TypeDataBundle,
		Names:     Names{FA: "۱ گیگ", PRS: "۱ گیگ", EN: "1 GB"},
		FaceValue: money.Money{Amount: 10000, Currency: "AFN"},
		DataMB:    ptr(1024), ValidityDays: ptr(30),
	}
}

var af = Operator{CountryCode: "AF"}

func TestProductNormalize(t *testing.T) {
	p := validProduct()
	p.Code, p.Names.EN = " ROSHAN-DATA-1GB ", " 1 GB "
	if err := p.Normalize(af); err != nil {
		t.Fatal(err)
	}
	if p.Status != StatusDraft || p.Code != "ROSHAN-DATA-1GB" || p.Names.EN != "1 GB" || p.Attributes == nil {
		t.Fatalf("not normalized: %+v", p)
	}

	cases := []struct {
		name   string
		mutate func(*Product)
		op     Operator
		field  string
	}{
		{"bad code", func(p *Product) { p.Code = "lower" }, af, "code"},
		{"missing name", func(p *Product) { p.Names.PRS = " " }, af, "name_prs"},
		{"long name", func(p *Product) { p.Names.FA = strings.Repeat("ن", 201) }, af, "name_fa"},
		{"long Pashto name", func(p *Product) { p.Names.PS = strings.Repeat("ښ", 201) }, af, "name_ps"},
		{"bad status", func(p *Product) { p.Status = "live" }, af, "status"},
		{"zero amount", func(p *Product) { p.FaceValue.Amount = 0 }, af, "face_value.amount"},
		{"wrong currency", func(p *Product) { p.FaceValue.Currency = "IRR" }, af, "face_value.currency"},
		{"unknown country", func(*Product) {}, Operator{CountryCode: "XX"}, "face_value.currency"},
		{"bundle without data", func(p *Product) { p.DataMB = nil }, af, "data_mb"},
		{"bundle zero data", func(p *Product) { p.DataMB = ptr(0) }, af, "data_mb"},
		{"bundle without validity", func(p *Product) { p.ValidityDays = nil }, af, "validity_days"},
		{"airtime with data", func(p *Product) { p.Type = TypeAirtime }, af, "data_mb"},
		{"airtime bad validity", func(p *Product) { p.Type, p.DataMB, p.ValidityDays = TypeAirtime, nil, ptr(-1) }, af, "validity_days"},
		{"bad type", func(p *Product) { p.Type = "voucher" }, af, "type"},
		{"huge attributes", func(p *Product) { p.Attributes = map[string]any{"x": strings.Repeat("a", 5000)} }, af, "attributes"},
	}
	for _, c := range cases {
		p := validProduct()
		c.mutate(&p)
		err := p.Normalize(c.op)
		var fe FieldErrors
		if !errors.As(err, &fe) || fe[c.field] == "" || fe.Error() == "" {
			t.Errorf("%s: want error on %s, got %v", c.name, c.field, err)
		}
	}

	airtime := validProduct()
	airtime.Type, airtime.DataMB, airtime.ValidityDays = TypeAirtime, nil, nil
	if err := airtime.Normalize(af); err != nil {
		t.Fatalf("airtime: %v", err)
	}
}

func TestCanTransition(t *testing.T) {
	all := []string{StatusDraft, StatusPublished, StatusArchived}
	allowed := map[[2]string]bool{
		{StatusDraft, StatusPublished}:    true,
		{StatusDraft, StatusArchived}:     true,
		{StatusPublished, StatusArchived}: true,
		{StatusArchived, StatusDraft}:     true,
	}
	for _, from := range all {
		for _, to := range all {
			want := from == to || allowed[[2]string{from, to}]
			if got := CanTransition(from, to); got != want {
				t.Errorf("%s -> %s = %v, want %v", from, to, got, want)
			}
		}
	}
}

func TestValidateMappings(t *testing.T) {
	ok := []ProviderMapping{{"mock", "R-100", 10, true}, {"acme", "X1", 20, false}}
	if err := ValidateMappings(ok); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMappings(nil); err != nil {
		t.Fatal("empty list must be valid (removes all mappings)")
	}
	bad := map[string][]ProviderMapping{
		"provider_code": {{"Mock!", "x", 1, true}},
		"provider_sku":  {{"mock", "", 1, true}},
		"priority":      {{"mock", "x", 1001, true}},
	}
	bad["items"] = make([]ProviderMapping, 21)
	for i := range bad["items"] {
		bad["items"][i] = ProviderMapping{ProviderCode: "p" + string(rune('a'+i)) + "x", ProviderSKU: "s", Priority: 1}
	}
	for field, ms := range bad {
		var fe FieldErrors
		if err := ValidateMappings(ms); !errors.As(err, &fe) || fe[field] == "" {
			t.Errorf("%s: got %v", field, err)
		}
	}
	dup := []ProviderMapping{{"mock", "a", 1, true}, {"mock", "b", 2, true}}
	var fe FieldErrors
	if err := ValidateMappings(dup); !errors.As(err, &fe) || !strings.Contains(fe["provider_code"], "duplicate") {
		t.Errorf("duplicate: %v", err)
	}
}
