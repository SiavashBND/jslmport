package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/sony/gobreaker/v2"
	"golang.org/x/time/rate"

	"github.com/siavashbnd/jslmport/services/provider-engine/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/mask"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

const Producer = "provider-engine"

// Error codes (CLAUDE.md §5).
const (
	CodeOrderMismatch     = "SUPPLIER_ORDER_MISMATCH"
	CodeProductNotFound   = "PRODUCT_NOT_FOUND"
	CodeProductInactive   = "PRODUCT_UNAVAILABLE"
	CodeFaceValueMismatch = "FACE_VALUE_MISMATCH"
	CodeOperatorMismatch  = "OPERATOR_MISMATCH"
	CodeNoProvider        = "NO_PROVIDER_AVAILABLE"
	CodeNotRetryable      = "SUPPLIER_ORDER_NOT_RETRYABLE"
	CodeUnknownProvider   = "UNKNOWN_PROVIDER"
	CodeInvalidSignature  = "INVALID_CALLBACK_SIGNATURE"
	CodeIPForbidden       = "CALLBACK_IP_NOT_ALLOWED"
	CodeConcurrent        = "CONCURRENT_MODIFICATION"
)

var (
	requestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_requests_total", Help: "Supplier requests by provider and result (succeeded, failed, unknown, processing, needs_review, not_sent).",
	}, []string{"provider", "result"})
	latency = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "provider_latency_seconds", Help: "Supplier calls by provider and operation.",
		Buckets: []float64{.05, .1, .25, .5, 1, 2, 4, 8},
	}, []string{"provider", "operation"})
	reviewTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_requests_needs_review_total", Help: "Top-ups the supplier reported differently from the order (held for a person).",
	}, []string{"provider"})
	escalatedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_requests_escalated_total", Help: "Top-ups whose outcome stayed unknown past the escalation age.",
	}, []string{"provider"})
	healthGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "provider_healthy", Help: "1 when the supplier's last health check passed.",
	}, []string{"provider"})
	callbacksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_callbacks_total", Help: "Supplier callbacks by result.",
	}, []string{"provider", "result"})
)

// Config tunes the engine. Zero values take the defaults.
type Config struct {
	// CallTimeout bounds every supplier call (CLAUDE.md: 8 s).
	CallTimeout time.Duration
	// FirstPollAfter: a request whose answer never came is first queried
	// this long after it was sent.
	FirstPollAfter time.Duration
	// EscalateAfter: an outcome unknown for this long is escalated to a
	// person (it is still never re-sent or refunded automatically).
	EscalateAfter time.Duration
	NotFound      domain.NotFoundRule
	// RatePerSecond and Burst limit calls per supplier.
	RatePerSecond float64
	Burst         int
	// Breaker opens after this many consecutive call errors, for OpenFor.
	BreakerFailures uint32
	BreakerOpenFor  time.Duration
}

func (c Config) withDefaults() Config {
	if c.CallTimeout <= 0 {
		c.CallTimeout = 8 * time.Second
	}
	if c.FirstPollAfter <= 0 {
		c.FirstPollAfter = 30 * time.Second
	}
	if c.EscalateAfter <= 0 {
		c.EscalateAfter = 12 * time.Hour
	}
	if c.NotFound.Times <= 0 {
		c.NotFound = domain.DefaultNotFoundRule
	}
	if c.RatePerSecond <= 0 {
		c.RatePerSecond = 20
	}
	if c.Burst <= 0 {
		c.Burst = 10
	}
	if c.BreakerFailures == 0 {
		c.BreakerFailures = 5
	}
	if c.BreakerOpenFor <= 0 {
		c.BreakerOpenFor = 30 * time.Second
	}
	return c
}

type Service struct {
	Repo      Repository
	Catalog   Catalog
	Providers map[string]Provider
	// CallbackAllowlist restricts callbacks per supplier to these networks.
	CallbackAllowlist map[string][]netip.Prefix
	Config            Config
	Log               *slog.Logger
	Now               func() time.Time

	once     sync.Once
	cfg      Config
	breakers map[string]*gobreaker.CircuitBreaker[domain.Result]
	limiters map[string]*rate.Limiter
}

func (s *Service) init() {
	s.once.Do(func() {
		s.cfg = s.Config.withDefaults()
		s.breakers = map[string]*gobreaker.CircuitBreaker[domain.Result]{}
		s.limiters = map[string]*rate.Limiter{}
		for code := range s.Providers {
			s.breakers[code] = gobreaker.NewCircuitBreaker[domain.Result](gobreaker.Settings{
				Name: code, Timeout: s.cfg.BreakerOpenFor, MaxRequests: 1,
				ReadyToTrip: func(c gobreaker.Counts) bool { return c.ConsecutiveFailures >= s.cfg.BreakerFailures },
				OnStateChange: func(name string, from, to gobreaker.State) {
					s.Log.Warn("supplier circuit breaker changed", "provider", name, "from", from.String(), "to", to.String())
				},
			})
			s.limiters[code] = rate.NewLimiter(rate.Limit(s.cfg.RatePerSecond), s.cfg.Burst)
		}
	})
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

// ---- submit -----------------------------------------------------------------

var msisdnAF = regexp.MustCompile(`^\+937[0-9]{8}$`)

type SubmitInput struct {
	OrderID          uuid.UUID   `json:"order_id"`
	ProductID        uuid.UUID   `json:"product_id"`
	RecipientMSISDN  string      `json:"recipient_msisdn"`
	FaceValue        money.Money `json:"face_value"`
	ExcludeProviders []string    `json:"exclude_providers"`
}

func (in SubmitInput) validate() error {
	bad := map[string]any{}
	if in.OrderID == uuid.Nil {
		bad["order_id"] = "required"
	}
	if in.ProductID == uuid.Nil {
		bad["product_id"] = "required"
	}
	if !msisdnAF.MatchString(in.RecipientMSISDN) {
		bad["recipient_msisdn"] = "must be an Afghan mobile number in E.164 (+937XXXXXXXX)"
	}
	if err := in.FaceValue.Validate(); err != nil || in.FaceValue.Amount <= 0 {
		bad["face_value"] = "must be a positive amount in a supported currency"
	}
	if len(bad) > 0 {
		return apperr.Validation("invalid supplier order", bad)
	}
	return nil
}

func (in SubmitInput) hash() string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d|%s", in.OrderID, in.ProductID, in.RecipientMSISDN,
		in.FaceValue.Amount, in.FaceValue.Currency)))
	return hex.EncodeToString(h[:])
}

// Submit accepts the top-up of a paid order. It never calls the supplier
// itself: the request is stored as pending and the dispatcher sends it. It
// is idempotent per order: the same order with the same details returns
// the stored supplier order; other details are refused (409). created
// reports a new supplier order.
func (s *Service) Submit(ctx context.Context, in SubmitInput) (domain.Order, []domain.Request, bool, error) {
	s.init()
	if err := in.validate(); err != nil {
		return domain.Order{}, nil, false, err
	}
	ctx = reqctx.WithOrderID(ctx, in.OrderID.String())
	if o, reqs, done, err := s.existing(ctx, in); done || err != nil {
		return o, reqs, false, err
	}

	// The catalog is the reference: the amount to top up and the operator
	// must match it, so a tampered or stale request is refused here.
	p, err := s.Catalog.Product(ctx, in.ProductID)
	if err != nil {
		return domain.Order{}, nil, false, err
	}
	if p == nil {
		return domain.Order{}, nil, false, apperr.BusinessRule(CodeProductNotFound, "product does not exist")
	}
	if p.Status != "published" {
		return domain.Order{}, nil, false, apperr.BusinessRule(CodeProductInactive, "product is not on sale")
	}
	if p.FaceValue != in.FaceValue {
		s.Log.ErrorContext(ctx, "top-up refused: face value differs from the catalog",
			"product_id", in.ProductID, "requested", in.FaceValue.Amount, "catalog", p.FaceValue.Amount)
		return domain.Order{}, nil, false, apperr.BusinessRule(CodeFaceValueMismatch, "face value does not match the product")
	}
	op, err := s.Catalog.DetectOperator(ctx, in.RecipientMSISDN)
	if err != nil {
		return domain.Order{}, nil, false, err
	}
	if op == "" || op != p.OperatorCode {
		return domain.Order{}, nil, false, apperr.BusinessRule(CodeOperatorMismatch, "the number does not belong to the product's operator")
	}
	m, err := s.pick(ctx, in.ProductID, in.ExcludeProviders, nil)
	if err != nil {
		return domain.Order{}, nil, false, err
	}

	now := s.now()
	cid := reqctx.CorrelationID(ctx)
	if cid == "" {
		cid = in.OrderID.String()
	}
	o := domain.Order{
		ID: uuid.New(), OrderID: in.OrderID, ProductID: in.ProductID, OperatorCode: p.OperatorCode,
		RecipientMSISDN: in.RecipientMSISDN, FaceValue: in.FaceValue, Status: domain.OrderAccepted,
		ProviderCode: &m.ProviderCode, CorrelationID: cid, RequestHash: in.hash(), Version: 1,
		CreatedAt: now, UpdatedAt: now,
	}
	r := newRequest(o, m, 1, "system", now)
	ev, err := s.createdEvent(ctx, o, r)
	if err != nil {
		return domain.Order{}, nil, false, err
	}
	switch err := s.Repo.CreateOrder(ctx, o, r, []Event{ev}); {
	case errors.Is(err, ErrDuplicate):
		// A concurrent submit of the same order won the race.
		if o, reqs, done, err := s.existing(ctx, in); done || err != nil {
			return o, reqs, false, err
		}
		return domain.Order{}, nil, false, fmt.Errorf("supplier order vanished after duplicate")
	case err != nil:
		return domain.Order{}, nil, false, err
	}
	s.Log.InfoContext(ctx, "top-up accepted", "supplier_order_id", o.ID, "provider", m.ProviderCode,
		"request_ref", r.RequestRef, "msisdn", mask.Phone(o.RecipientMSISDN), "face_value", o.FaceValue.Amount)
	return o, []domain.Request{r}, true, nil
}

func (s *Service) existing(ctx context.Context, in SubmitInput) (domain.Order, []domain.Request, bool, error) {
	o, err := s.Repo.GetOrderByOrderID(ctx, in.OrderID)
	if err != nil || o == nil {
		return domain.Order{}, nil, false, err
	}
	if o.RequestHash != in.hash() {
		s.Log.ErrorContext(ctx, "top-up re-submitted with other details", "supplier_order_id", o.ID)
		return domain.Order{}, nil, true, apperr.New(http.StatusConflict, CodeOrderMismatch,
			"this order was already submitted with different details")
	}
	reqs, err := s.Repo.Requests(ctx, o.ID)
	return *o, reqs, true, err
}

func newRequest(o domain.Order, m Mapping, attempt int, by string, now time.Time) domain.Request {
	return domain.Request{
		ID: uuid.New(), SupplierOrderID: o.ID, OrderID: o.OrderID, ProviderCode: m.ProviderCode,
		ProviderSKU: m.ProviderSKU, Attempt: attempt, RequestRef: domain.RequestRef(o.OrderID, attempt),
		Status: domain.RequestPending, RequestedBy: by, Version: 1, CreatedAt: now, UpdatedAt: now,
	}
}

// pick chooses the supplier for a product: active mappings by priority,
// skipping excluded, unknown, unhealthy and open-circuit suppliers. With
// prefer, suppliers not in it come first (a manual retry moves on to a
// supplier that has not failed this order yet).
func (s *Service) pick(ctx context.Context, productID uuid.UUID, exclude, tried []string) (Mapping, error) {
	ms, err := s.Catalog.Mappings(ctx, productID)
	if err != nil {
		return Mapping{}, err
	}
	health, err := s.Repo.Health(ctx)
	if err != nil {
		return Mapping{}, err
	}
	unhealthy := map[string]bool{}
	for _, h := range health {
		if !h.Healthy {
			unhealthy[h.ProviderCode] = true
		}
	}
	var ok []Mapping
	for _, m := range ms {
		_, known := s.Providers[m.ProviderCode]
		if !m.Active || !known || slices.Contains(exclude, m.ProviderCode) || unhealthy[m.ProviderCode] ||
			s.breakers[m.ProviderCode].State() == gobreaker.StateOpen {
			continue
		}
		ok = append(ok, m)
	}
	slices.SortStableFunc(ok, func(a, b Mapping) int {
		ta, tb := slices.Contains(tried, a.ProviderCode), slices.Contains(tried, b.ProviderCode)
		if ta != tb {
			if ta {
				return 1
			}
			return -1
		}
		return a.Priority - b.Priority
	})
	if len(ok) == 0 {
		return Mapping{}, apperr.BusinessRule(CodeNoProvider, "no supplier can take this product right now")
	}
	return ok[0], nil
}

// ---- read ---------------------------------------------------------------------

func (s *Service) Get(ctx context.Context, id uuid.UUID) (domain.Order, []domain.Request, error) {
	o, err := s.Repo.GetOrder(ctx, id)
	if err != nil {
		return domain.Order{}, nil, err
	}
	if o == nil {
		return domain.Order{}, nil, apperr.NotFound("supplier order not found")
	}
	reqs, err := s.Repo.Requests(ctx, o.ID)
	return *o, reqs, err
}

// MaxListWindow bounds one listing (reconciliation reads a day at a time).
const MaxListWindow = 31 * 24 * time.Hour

// List pages supplier orders created in [from, to) for reconciliation.
// Recipient numbers are not part of the answer (see toOrder).
func (s *Service) List(ctx context.Context, from, to time.Time, after *Cursor, limit int) ([]domain.Order, *Cursor, error) {
	if !from.Before(to) || to.Sub(from) > MaxListWindow {
		return nil, nil, apperr.Validation("invalid window", map[string]any{"to": "must be after from, at most 31 days"})
	}
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	items, err := s.Repo.ListOrders(ctx, from, to, after, limit+1)
	if err != nil {
		return nil, nil, err
	}
	var next *Cursor
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return items, next, nil
}

func (s *Service) Products(ctx context.Context, code string) ([]ProviderProduct, error) {
	p, ok := s.Providers[code]
	if !ok {
		return nil, apperr.NotFound("unknown supplier")
	}
	ctx, cancel := context.WithTimeout(ctx, s.callTimeout())
	defer cancel()
	return p.GetProducts(ctx)
}

func (s *Service) callTimeout() time.Duration {
	s.init()
	return s.cfg.CallTimeout
}

// ---- manual retry ---------------------------------------------------------------

type RetryInput struct {
	AdminID          string   `json:"admin_id"`
	Reason           string   `json:"reason"`
	ExcludeProviders []string `json:"exclude_providers"`
}

// Retry sends the top-up again after a definitive failure, on an admin's
// explicit request only. It is refused while any earlier request may still
// top up (open, unknown, under review or succeeded): the engine never
// retries automatically and never risks a second top-up.
func (s *Service) Retry(ctx context.Context, id uuid.UUID, in RetryInput) (domain.Order, []domain.Request, error) {
	s.init()
	in.AdminID, in.Reason = strings.TrimSpace(in.AdminID), strings.TrimSpace(in.Reason)
	if in.AdminID == "" || in.Reason == "" {
		return domain.Order{}, nil, apperr.Validation("admin_id and reason are required", map[string]any{"admin_id": "required", "reason": "required"})
	}
	o, reqs, err := s.Get(ctx, id)
	if err != nil {
		return domain.Order{}, nil, err
	}
	ctx = reqctx.WithOrderID(reqctx.WithCorrelationID(ctx, o.CorrelationID), o.OrderID.String())
	if err := domain.CanStartRequest(reqs, true); err != nil {
		return domain.Order{}, nil, apperr.New(http.StatusConflict, CodeNotRetryable, err.Error())
	}
	var tried []string
	for _, r := range reqs {
		tried = append(tried, r.ProviderCode)
	}
	m, err := s.pick(ctx, o.ProductID, in.ExcludeProviders, tried)
	if err != nil {
		return domain.Order{}, nil, err
	}
	now := s.now()
	prev := o.Version
	r := newRequest(o, m, len(reqs)+1, "admin:"+in.AdminID, now)
	o.Status, o.ProviderCode, o.ProviderReference, o.Error = domain.OrderAccepted, &m.ProviderCode, nil, nil
	o.Version, o.UpdatedAt = prev+1, now
	ev, err := s.createdEvent(ctx, o, r)
	if err != nil {
		return domain.Order{}, nil, err
	}
	switch err := s.Repo.AddRequest(ctx, o, prev, r, []Event{ev}); {
	case errors.Is(err, ErrDuplicate), errors.Is(err, ErrVersionConflict):
		return domain.Order{}, nil, apperr.New(http.StatusConflict, CodeConcurrent, "the order changed meanwhile, reload it")
	case err != nil:
		return domain.Order{}, nil, err
	}
	s.Log.WarnContext(ctx, "manual top-up retry", "supplier_order_id", o.ID, "attempt", r.Attempt,
		"provider", m.ProviderCode, "admin_id", in.AdminID, "reason", in.Reason)
	return o, append(reqs, r), nil
}

// Recheck asks the supplier for the status of the order's open request now.
func (s *Service) Recheck(ctx context.Context, id uuid.UUID) (domain.Order, []domain.Request, error) {
	o, reqs, err := s.Get(ctx, id)
	if err != nil {
		return o, reqs, err
	}
	for _, r := range reqs {
		if r.Status == domain.RequestSent || r.Status == domain.RequestProcessing || r.Status == domain.RequestUnknown {
			if err := s.poll(ctx, r); err != nil {
				return o, reqs, err
			}
		}
	}
	return s.Get(ctx, id)
}

// ---- events -------------------------------------------------------------------

func (s *Service) event(ctx context.Context, o domain.Order, typ string, payload any) (Event, error) {
	ctx = reqctx.WithCorrelationID(ctx, o.CorrelationID)
	env, err := events.New(ctx, Producer, typ, 1, o.ID.String(), payload)
	if err != nil {
		return Event{}, err
	}
	return Event{RoutingKey: events.RoutingKey("provider", typ), Envelope: env}, nil
}

func (s *Service) createdEvent(ctx context.Context, o domain.Order, r domain.Request) (Event, error) {
	return s.event(ctx, o, "SupplierOrderCreated", map[string]any{
		"supplier_order_id": o.ID, "order_id": o.OrderID, "provider_code": r.ProviderCode,
		"request_ref": r.RequestRef, "attempt": r.Attempt,
	})
}
