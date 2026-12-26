package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/pricing-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Two-person change error codes.
const (
	CodeSameAdmin       = "SAME_ADMIN_NOT_ALLOWED"
	CodeChangePending   = "CHANGE_REQUEST_PENDING"
	CodeChangeDecided   = "CHANGE_REQUEST_DECIDED"
	CodeChangeStale     = "CHANGE_INPUTS_STALE"
	CodeChangeAdminInfo = "ADMIN_REQUIRED"
)

// ErrDuplicate: a manual rate request is already waiting.
var ErrDuplicate = errors.New("duplicate")

// ErrDecided: someone else decided the request first.
var ErrDecided = errors.New("already decided")

// ChangeRequest is a manual rate or rule change waiting for (or decided by)
// a second admin.
type ChangeRequest struct {
	ID           uuid.UUID       `json:"id"`
	Kind         string          `json:"kind"`
	Payload      json.RawMessage `json:"payload"`
	Result       json.RawMessage `json:"result"`
	Flagged      bool            `json:"flagged"`
	RequestedBy  string          `json:"requested_by"`
	Reason       string          `json:"reason"`
	Status       string          `json:"status"`
	DecidedBy    *string         `json:"decided_by"`
	DecisionNote *string         `json:"decision_note"`
	DecidedAt    *time.Time      `json:"decided_at"`
	AppliedID    *uuid.UUID      `json:"applied_id"`
	CreatedAt    time.Time       `json:"created_at"`
}

// ChangeQuery filters ListChanges.
type ChangeQuery struct {
	Status, Kind string
	Cursor       *uuid.UUID
	Limit        int
}

// ChangeRepository stores change requests. DecideChange applies the change
// (inserting the rate or rule) and records the decision in one
// transaction; it returns ErrDecided if the request is no longer pending.
type ChangeRepository interface {
	CreateChange(ctx context.Context, c ChangeRequest) error
	Change(ctx context.Context, id uuid.UUID) (*ChangeRequest, error)
	ListChanges(ctx context.Context, q ChangeQuery) ([]ChangeRequest, error)
	DecideChange(ctx context.Context, c ChangeRequest, rate *domain.FxRate, rule *domain.Rule) error
}

var (
	fxDeviation = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pricing_fx_reference_deviation_bps",
		Help: "Difference between the toman rate of the last manual rate request and the reference source, in basis points.",
	})
	changeRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pricing_change_requests_total", Help: "Manual rate and rule change requests by kind and outcome.",
	}, []string{"kind", "result"})
)

// ChangeInput is a request for a change: exactly one of FX or Rule.
type ChangeInput struct {
	Kind    string
	AdminID string
	Reason  string
	FX      *domain.FxChange
	Rule    *domain.Rule
}

func cleanAdmin(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || strings.EqualFold(id, "system") || len(id) > 100 {
		return "", apperr.Validation("invalid admin", map[string]any{"admin_id": "the person's id, not system, at most 100 characters"})
	}
	return id, nil
}

// RequestChange validates and records a manual change. Nothing is applied
// until a second, different admin approves it.
func (s *Service) RequestChange(ctx context.Context, in ChangeInput) (ChangeRequest, error) {
	admin, err := cleanAdmin(in.AdminID)
	if err != nil {
		return ChangeRequest{}, err
	}
	reason := strings.TrimSpace(in.Reason)
	if len(reason) < 3 || len(reason) > 500 {
		return ChangeRequest{}, apperr.Validation("invalid reason", map[string]any{"reason": "3 to 500 characters"})
	}
	c := ChangeRequest{ID: uuid.Must(uuid.NewV7()), Kind: in.Kind, RequestedBy: admin, Reason: reason,
		Status: "pending", CreatedAt: s.now()}
	var result any
	switch {
	case in.Kind == domain.ChangeFxRate && in.FX != nil && in.Rule == nil:
		res, err := in.FX.Check(s.Cfg.FX, s.now())
		if err != nil {
			return ChangeRequest{}, fieldErrors("invalid rate change", err)
		}
		fxDeviation.Set(float64(res.DeviationBPS))
		c.Flagged, result = res.Flagged, res
		c.Payload, _ = json.Marshal(in.FX)
	case in.Kind == domain.ChangePricingRule && in.Rule != nil && in.FX == nil:
		if err := in.Rule.Validate(); err != nil {
			return ChangeRequest{}, fieldErrors("invalid pricing rule", err)
		}
		result = map[string]any{"margin_bps": in.Rule.MarginBPS, "scope": in.Rule.Scope}
		c.Payload, _ = json.Marshal(ruleJSON(*in.Rule))
	default:
		return ChangeRequest{}, apperr.Validation("invalid change", map[string]any{"kind": "fx_rate with fx_rate, or pricing_rule with rule"})
	}
	c.Result, _ = json.Marshal(result)
	if err := s.Repo.CreateChange(ctx, c); err != nil {
		if errors.Is(err, ErrDuplicate) {
			return ChangeRequest{}, apperr.New(http.StatusConflict, CodeChangePending, "a manual rate change is already waiting for approval")
		}
		return ChangeRequest{}, err
	}
	changeRequests.WithLabelValues(c.Kind, "requested").Inc()
	if c.Flagged {
		changeRequests.WithLabelValues(c.Kind, "flagged").Inc()
		s.Log.WarnContext(ctx, "manual rate differs from the reference source above the alert threshold",
			"change_id", c.ID, "result", string(c.Result), "requested_by", admin)
	}
	s.Log.InfoContext(ctx, "change requested", "change_id", c.ID, "kind", c.Kind, "requested_by", admin)
	return c, nil
}

func (s *Service) Change(ctx context.Context, id uuid.UUID) (ChangeRequest, error) {
	c, err := s.Repo.Change(ctx, id)
	if err != nil {
		return ChangeRequest{}, err
	}
	if c == nil {
		return ChangeRequest{}, apperr.NotFound("change request not found")
	}
	return *c, nil
}

func (s *Service) ListChanges(ctx context.Context, q ChangeQuery) ([]ChangeRequest, error) {
	return s.Repo.ListChanges(ctx, q)
}

// DecideChange approves (applying the change) or rejects a pending request.
// The approver must differ from the requester; the database checks it too.
// A rate change is checked again on approval: its inputs must still be
// fresh and its window not over.
func (s *Service) DecideChange(ctx context.Context, id uuid.UUID, adminID string, approve bool, note string) (ChangeRequest, error) {
	admin, err := cleanAdmin(adminID)
	if err != nil {
		return ChangeRequest{}, err
	}
	c, err := s.Change(ctx, id)
	if err != nil {
		return ChangeRequest{}, err
	}
	if c.Status != "pending" {
		return ChangeRequest{}, apperr.New(http.StatusConflict, CodeChangeDecided, "the change request is already decided")
	}
	if strings.EqualFold(strings.TrimSpace(c.RequestedBy), admin) {
		return ChangeRequest{}, apperr.New(http.StatusForbidden, CodeSameAdmin, "the admin who requested a change cannot approve it")
	}
	note = strings.TrimSpace(note)
	now := s.now()
	c.DecidedBy, c.DecisionNote, c.DecidedAt = &admin, &note, &now
	var rate *domain.FxRate
	var rule *domain.Rule
	c.Status = "rejected"
	if approve {
		c.Status = "approved"
		applied := uuid.New()
		c.AppliedID = &applied
		actor := c.RequestedBy + " (approved by " + admin + ")"
		switch c.Kind {
		case domain.ChangeFxRate:
			var fx domain.FxChange
			if err := json.Unmarshal(c.Payload, &fx); err != nil {
				return ChangeRequest{}, err
			}
			res, err := fx.Check(s.Cfg.FX, s.now())
			if err != nil {
				return ChangeRequest{}, apperr.BusinessRule(CodeChangeStale, "the rate inputs are no longer valid; reject and request again").
					WithDetails(map[string]any{"problems": err.Error()})
			}
			// The pay leg ("irr_per_usd" in the form) is in the deployment's first pay currency.
			rate = &domain.FxRate{ID: applied, Base: "AFN", Quote: s.Cfg.PayCurrencies[0], Rate: res.Rate, Source: fx.Source(c.ID.String(), res),
				RecordedAt: s.now(), ValidFrom: fx.ValidFrom.UTC(), ValidUntil: fx.ValidUntil.UTC(), CreatedBy: actor}
			if err := rate.Validate(); err != nil {
				return ChangeRequest{}, fieldErrors("invalid fx rate", err)
			}
		case domain.ChangePricingRule:
			var rj ruleJSONT
			if err := json.Unmarshal(c.Payload, &rj); err != nil {
				return ChangeRequest{}, err
			}
			r := rj.rule()
			r.ID, r.CreatedAt, r.CreatedBy = applied, s.now(), actor
			if err := r.Validate(); err != nil {
				return ChangeRequest{}, fieldErrors("invalid pricing rule", err)
			}
			rule = &r
		}
	}
	if err := s.Repo.DecideChange(ctx, c, rate, rule); err != nil {
		if errors.Is(err, ErrDecided) {
			return ChangeRequest{}, apperr.New(http.StatusConflict, CodeChangeDecided, "the change request is already decided")
		}
		return ChangeRequest{}, err
	}
	changeRequests.WithLabelValues(c.Kind, c.Status).Inc()
	s.Log.InfoContext(ctx, "change decided", "change_id", c.ID, "kind", c.Kind, "status", c.Status,
		"requested_by", c.RequestedBy, "decided_by", admin)
	return c, nil
}

// ruleJSONT is a pricing rule as stored in a change request.
type ruleJSONT struct {
	Scope       string       `json:"scope"`
	ScopeRef    *string      `json:"scope_ref"`
	MarginBPS   int          `json:"margin_bps"`
	DiscountBPS int          `json:"discount_bps"`
	FixedFee    *money.Money `json:"fixed_fee"`
	Priority    int          `json:"priority"`
	Active      bool         `json:"active"`
	ValidFrom   time.Time    `json:"valid_from"`
	ValidUntil  *time.Time   `json:"valid_until"`
}

func ruleJSON(r domain.Rule) ruleJSONT {
	return ruleJSONT{Scope: r.Scope, ScopeRef: r.ScopeRef, MarginBPS: r.MarginBPS, DiscountBPS: r.DiscountBPS,
		FixedFee: r.FixedFee, Priority: r.Priority, Active: r.Active, ValidFrom: r.ValidFrom, ValidUntil: r.ValidUntil}
}

func (j ruleJSONT) rule() domain.Rule {
	return domain.Rule{Scope: j.Scope, ScopeRef: j.ScopeRef, MarginBPS: j.MarginBPS, DiscountBPS: j.DiscountBPS,
		FixedFee: j.FixedFee, Priority: j.Priority, Active: j.Active, ValidFrom: j.ValidFrom, ValidUntil: j.ValidUntil}
}
