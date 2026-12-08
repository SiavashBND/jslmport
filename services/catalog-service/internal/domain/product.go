package domain

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Product types.
const (
	TypeAirtime    = "airtime"
	TypeDataBundle = "data_bundle"
)

// Product statuses.
const (
	StatusDraft     = "draft"
	StatusPublished = "published"
	StatusArchived  = "archived"
)

type Product struct {
	ID           uuid.UUID
	Code         string
	CategoryID   uuid.UUID
	OperatorID   uuid.UUID
	OperatorCode string
	Type         string
	Names        Names
	FaceValue    money.Money
	DataMB       *int
	ValidityDays *int
	Status       string
	Attributes   map[string]any
	Version      int
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// FieldErrors maps a field name to its problem.
type FieldErrors map[string]string

func (f FieldErrors) Error() string { return "invalid fields" }

func (f FieldErrors) orNil() error {
	if len(f) == 0 {
		return nil
	}
	return f
}

var codeRe = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{1,63}$`)

// MaxAttributesBytes bounds the free-form attributes document.
const MaxAttributesBytes = 4096

// Normalize trims text fields and checks every rule that does not need the
// database. op is the product's operator (its country fixes the currency).
func (p *Product) Normalize(op Operator) error {
	p.Code = strings.TrimSpace(p.Code)
	for _, s := range []*string{&p.Names.FA, &p.Names.PRS, &p.Names.PS, &p.Names.EN} {
		*s = strings.TrimSpace(*s)
	}
	if p.Status == "" {
		p.Status = StatusDraft
	}
	errs := FieldErrors{}
	if !codeRe.MatchString(p.Code) {
		errs["code"] = "2-64 characters: A-Z, 0-9, _ or -"
	}
	for field, v := range map[string]string{"name_fa": p.Names.FA, "name_prs": p.Names.PRS, "name_en": p.Names.EN} {
		if v == "" || utf8.RuneCountInString(v) > 200 {
			errs[field] = "required, at most 200 characters"
		}
	}
	if utf8.RuneCountInString(p.Names.PS) > 200 {
		errs["name_ps"] = "at most 200 characters"
	}
	switch p.Status {
	case StatusDraft, StatusPublished, StatusArchived:
	default:
		errs["status"] = "must be draft, published or archived"
	}
	if p.FaceValue.Amount <= 0 {
		errs["face_value.amount"] = "must be positive"
	}
	if want, ok := CountryCurrency[op.CountryCode]; !ok || p.FaceValue.Currency != want {
		errs["face_value.currency"] = "must be the operator's currency " + want
	}
	switch p.Type {
	case TypeAirtime:
		if p.DataMB != nil {
			errs["data_mb"] = "not allowed for airtime"
		}
		if p.ValidityDays != nil && *p.ValidityDays <= 0 {
			errs["validity_days"] = "must be positive"
		}
	case TypeDataBundle:
		if p.DataMB == nil || *p.DataMB <= 0 {
			errs["data_mb"] = "required and positive for data bundles"
		}
		if p.ValidityDays == nil || *p.ValidityDays <= 0 {
			errs["validity_days"] = "required and positive for data bundles"
		}
	default:
		errs["type"] = "must be airtime or data_bundle"
	}
	if p.Attributes == nil {
		p.Attributes = map[string]any{}
	}
	if b, err := json.Marshal(p.Attributes); err != nil || len(b) > MaxAttributesBytes {
		errs["attributes"] = "must be a JSON object of at most 4 KiB"
	}
	return errs.orNil()
}

// allowedTransitions is the product lifecycle. Anything else is rejected.
var allowedTransitions = map[string][]string{
	StatusDraft:     {StatusPublished, StatusArchived},
	StatusPublished: {StatusArchived},
	StatusArchived:  {StatusDraft},
}

// CanTransition reports whether a product may move from one status to another.
// Staying in the same status is always allowed (a field-only update).
func CanTransition(from, to string) bool {
	if from == to {
		return true
	}
	for _, s := range allowedTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// ProviderMapping links a product to a provider SKU (reference data for
// provider-engine).
type ProviderMapping struct {
	ProviderCode string
	ProviderSKU  string
	Priority     int
	Active       bool
}

var providerCodeRe = regexp.MustCompile(`^[a-z0-9_-]{2,32}$`)

// MaxProviderMappings bounds a product's mapping list.
const MaxProviderMappings = 20

// ValidateMappings checks a full replacement list of mappings.
func ValidateMappings(ms []ProviderMapping) error {
	errs := FieldErrors{}
	if len(ms) > MaxProviderMappings {
		errs["items"] = "at most 20 mappings"
	}
	seen := map[string]bool{}
	for _, m := range ms {
		switch {
		case !providerCodeRe.MatchString(m.ProviderCode):
			errs["provider_code"] = "2-32 characters: a-z, 0-9, _ or -"
		case seen[m.ProviderCode]:
			errs["provider_code"] = "duplicate provider " + m.ProviderCode
		}
		seen[m.ProviderCode] = true
		if m.ProviderSKU == "" || len(m.ProviderSKU) > 128 {
			errs["provider_sku"] = "required, at most 128 characters"
		}
		if m.Priority < 0 || m.Priority > 1000 {
			errs["priority"] = "must be 0..1000"
		}
	}
	return errs.orNil()
}
