// Package app holds pricing use cases: recording rates and rules, issuing
// quotes and consuming them.
package app

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/pricing-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// Pricing error codes (CLAUDE.md §5).
const (
	CodeProductUnavailable = "PRODUCT_UNAVAILABLE"
	CodeFxRateUnavailable  = "FX_RATE_UNAVAILABLE"
	CodePayCurrency        = "PAY_CURRENCY_NOT_SUPPORTED"
	CodePricingRuleInvalid = "PRICING_RULE_INVALID"
	CodeQuoteExpired       = "QUOTE_EXPIRED"
	CodeQuoteConsumed      = "QUOTE_ALREADY_CONSUMED"
	CodeQuoteUserMismatch  = "QUOTE_USER_MISMATCH"
	CodeCatalogUnavailable = "CATALOG_UNAVAILABLE"
)

// Product is what pricing needs from catalog-service.
type Product struct {
	ID        uuid.UUID
	Snapshot  domain.ProductSnapshot
	FaceValue money.Money
}

// Catalog reads published products. It returns nil, nil when the product
// does not exist or is not published.
type Catalog interface {
	PublishedProduct(ctx context.Context, id uuid.UUID) (*Product, error)
}

type Repository interface {
	CurrentRate(ctx context.Context, base, quote string, at time.Time) (*domain.FxRate, error)
	CurrentRates(ctx context.Context, at time.Time) ([]domain.FxRate, error)
	CreateRate(ctx context.Context, r domain.FxRate) error

	Rules(ctx context.Context) ([]domain.Rule, error)
	CreateRule(ctx context.Context, r domain.Rule) error

	CreateQuote(ctx context.Context, q domain.Quote) error
	Quote(ctx context.Context, id uuid.UUID) (*domain.Quote, error)
	// UpdateQuote locks the quote, applies fn and stores the result in one
	// transaction. Returns nil, nil when absent.
	UpdateQuote(ctx context.Context, id uuid.UUID, fn func(q *domain.Quote) error) (*domain.Quote, error)

	ChangeRepository
}

type Config struct {
	PayCurrencies []string // supported pay currencies (Iran: IRR); the first is the one a two-person FX change sets
	// RoundUpTo is the step the total is rounded up to, per pay currency,
	// in minor units (IRR: 1000 rials). Missing means 1.
	RoundUpTo map[string]int64
	QuoteTTL  time.Duration
	// FX: sources and thresholds for manual rate changes (decision 2026-12).
	FX domain.FxPolicy
}

var (
	quotesIssued = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pricing_quotes_total", Help: "Quote requests by result.",
	}, []string{"result"})
	quotesConsumed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pricing_quote_consumptions_total", Help: "Quote consumptions by result.",
	}, []string{"result"})
)

type Service struct {
	Cfg     Config
	Repo    Repository
	Catalog Catalog
	Log     *slog.Logger
	Now     func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func fieldErrors(msg string, err error) error {
	var fe domain.FieldErrors
	if errors.As(err, &fe) {
		d := make(map[string]any, len(fe))
		for k, v := range fe {
			d[k] = v
		}
		return apperr.Validation(msg, d)
	}
	return err
}

// ---- rates and rules (admin) ------------------------------------------------------

func (s *Service) CreateRate(ctx context.Context, r domain.FxRate, actor string) (domain.FxRate, error) {
	if err := r.Validate(); err != nil {
		return domain.FxRate{}, fieldErrors("invalid fx rate", err)
	}
	r.ID, r.RecordedAt, r.CreatedBy = uuid.New(), s.now(), actor
	if err := s.Repo.CreateRate(ctx, r); err != nil {
		return domain.FxRate{}, err
	}
	s.Log.InfoContext(ctx, "fx rate recorded", "base", r.Base, "quote", r.Quote, "rate", r.Rate,
		"source", r.Source, "valid_from", r.ValidFrom, "valid_until", r.ValidUntil, "actor", actor)
	return r, nil
}

func (s *Service) CurrentRates(ctx context.Context) ([]domain.FxRate, error) {
	return s.Repo.CurrentRates(ctx, s.now())
}

func (s *Service) CreateRule(ctx context.Context, r domain.Rule, actor string) (domain.Rule, error) {
	if err := r.Validate(); err != nil {
		return domain.Rule{}, fieldErrors("invalid pricing rule", err)
	}
	r.ID, r.CreatedAt, r.CreatedBy = uuid.New(), s.now(), actor
	if err := s.Repo.CreateRule(ctx, r); err != nil {
		return domain.Rule{}, err
	}
	s.Log.InfoContext(ctx, "pricing rule created", "rule_id", r.ID, "scope", r.Scope, "margin_bps", r.MarginBPS, "actor", actor)
	return r, nil
}

func (s *Service) Rules(ctx context.Context) ([]domain.Rule, error) { return s.Repo.Rules(ctx) }

// ---- quotes -----------------------------------------------------------------------

// CreateQuote prices a published product for a user. The result snapshots
// the product, the rate and every step of the computation.
func (s *Service) CreateQuote(ctx context.Context, userID, productID uuid.UUID, payCurrency string) (domain.Quote, error) {
	q, err := s.createQuote(ctx, userID, productID, payCurrency)
	result := "issued"
	if err != nil {
		result = apperr.From(err).Code
	}
	quotesIssued.WithLabelValues(result).Inc()
	return q, err
}

func (s *Service) createQuote(ctx context.Context, userID, productID uuid.UUID, payCurrency string) (domain.Quote, error) {
	if !slices.Contains(s.Cfg.PayCurrencies, payCurrency) {
		return domain.Quote{}, apperr.BusinessRule(CodePayCurrency, "pay currency not supported").
			WithDetails(map[string]any{"supported": s.Cfg.PayCurrencies})
	}
	p, err := s.Catalog.PublishedProduct(ctx, productID)
	if err != nil {
		return domain.Quote{}, apperr.New(503, CodeCatalogUnavailable, "catalog is unavailable, try again").Wrap(err)
	}
	if p == nil {
		return domain.Quote{}, apperr.BusinessRule(CodeProductUnavailable, "product is not available")
	}
	now := s.now()
	rate, err := s.Repo.CurrentRate(ctx, p.FaceValue.Currency, payCurrency, now)
	if err != nil {
		return domain.Quote{}, err
	}
	if rate == nil {
		return domain.Quote{}, apperr.BusinessRule(CodeFxRateUnavailable, "no valid exchange rate right now").
			WithDetails(map[string]any{"base": p.FaceValue.Currency, "quote": payCurrency})
	}
	rules, err := s.Repo.Rules(ctx)
	if err != nil {
		return domain.Quote{}, err
	}
	rule := domain.SelectRule(rules, domain.Target{
		ProductID: p.ID, OperatorCode: p.Snapshot.OperatorCode, Country: domain.CurrencyCountry[p.FaceValue.Currency],
	}, now)
	if rule == nil {
		s.Log.WarnContext(ctx, "no pricing rule applies; quoting at cost", "product_id", p.ID)
	}
	round := s.Cfg.RoundUpTo[payCurrency]
	if round <= 0 {
		round = 1
	}
	b, err := domain.Compute(p.FaceValue, *rate, rule, round)
	if err != nil {
		s.Log.ErrorContext(ctx, "quote computation failed", "product_id", p.ID, "error", err)
		return domain.Quote{}, apperr.BusinessRule(CodePricingRuleInvalid, "the product cannot be priced right now")
	}
	ttl := s.Cfg.QuoteTTL
	if ttl <= 0 {
		ttl = domain.QuoteTTL
	}
	q := domain.Quote{
		ID: uuid.New(), UserID: userID, ProductID: p.ID, Product: p.Snapshot, FaceValue: p.FaceValue,
		PayAmount: b.Total, FxRateID: rate.ID, FxRate: b.FxRate, Breakdown: b,
		ExpiresAt: now.Add(ttl), CreatedAt: now,
	}
	if rule != nil {
		q.RuleID = &rule.ID
	}
	if err := s.Repo.CreateQuote(ctx, q); err != nil {
		return domain.Quote{}, err
	}
	s.Log.InfoContext(ctx, "quote issued", "quote_id", q.ID, "product_id", p.ID,
		"pay_amount", q.PayAmount.Amount, "pay_currency", q.PayAmount.Currency, "fx_rate_id", rate.ID)
	return q, nil
}

func (s *Service) Quote(ctx context.Context, id uuid.UUID) (domain.Quote, error) {
	q, err := s.Repo.Quote(ctx, id)
	if err != nil {
		return domain.Quote{}, err
	}
	if q == nil {
		return domain.Quote{}, apperr.NotFound("quote not found")
	}
	return *q, nil
}

// ConsumeQuote is called once by order-service when an order is created.
// It is idempotent on orderID.
func (s *Service) ConsumeQuote(ctx context.Context, id, orderID, userID uuid.UUID) (domain.Quote, error) {
	replay := false
	q, err := s.Repo.UpdateQuote(ctx, id, func(q *domain.Quote) error {
		err := q.Consume(orderID, userID, s.now())
		if domain.IsReplay(err) {
			replay = true
			return nil
		}
		return err
	})
	result := "consumed"
	switch {
	case err == nil && q == nil:
		err, result = apperr.NotFound("quote not found"), "not_found"
	case errors.Is(err, domain.ErrQuoteExpired):
		err, result = apperr.BusinessRule(CodeQuoteExpired, "quote expired, request a new one"), "expired"
	case errors.Is(err, domain.ErrQuoteConsumed):
		err, result = apperr.New(409, CodeQuoteConsumed, "quote already used by another order"), "conflict"
	case errors.Is(err, domain.ErrQuoteUserMismatch):
		err, result = apperr.BusinessRule(CodeQuoteUserMismatch, "quote was issued to another user"), "user_mismatch"
	case err != nil:
		result = "error"
	case replay:
		result = "replay"
	}
	quotesConsumed.WithLabelValues(result).Inc()
	if err != nil {
		return domain.Quote{}, err
	}
	s.Log.InfoContext(ctx, "quote consumed", "quote_id", id, "order_id", orderID, "replay", replay)
	return *q, nil
}
