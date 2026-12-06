package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/catalog-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
)

// Page limits (CLAUDE.md §5).
const (
	DefaultLimit = 20
	MaxLimit     = 100
)

var (
	cacheRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "catalog_cache_requests_total", Help: "Public read-model cache lookups by result.",
	}, []string{"result"})
	detections = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "catalog_operator_detections_total", Help: "Operator detection requests by result.",
	}, []string{"result"})
)

type Service struct {
	Repo  Repository
	Cache Cache // optional
	Log   *slog.Logger
	Now   func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// cached serves key from the cache, or loads, stores and returns it. Cache
// failures are logged and never fail the request: Postgres stays the source
// of truth.
func cached[T any](ctx context.Context, s *Service, key string, load func() (T, error)) (T, error) {
	var v T
	resolved := ""
	if s.Cache != nil {
		r, hit, err := s.Cache.Get(ctx, key, &v)
		resolved = r
		switch {
		case err != nil:
			cacheRequests.WithLabelValues("error").Inc()
			s.Log.WarnContext(ctx, "cache read failed", "key", key, "error", err)
		case hit:
			cacheRequests.WithLabelValues("hit").Inc()
			return v, nil
		default:
			cacheRequests.WithLabelValues("miss").Inc()
		}
	}
	v, err := load()
	if err != nil {
		return v, err
	}
	if resolved != "" {
		if err := s.Cache.Set(ctx, resolved, v); err != nil {
			s.Log.WarnContext(ctx, "cache write failed", "key", key, "error", err)
		}
	}
	return v, nil
}

func (s *Service) invalidate(ctx context.Context) {
	if s.Cache == nil {
		return
	}
	if err := s.Cache.Invalidate(ctx); err != nil {
		// Entries expire within the cache TTL (5 min) anyway.
		s.Log.ErrorContext(ctx, "cache invalidation failed; stale reads possible until TTL", "error", err)
	}
}

// ---- public reads -------------------------------------------------------------

func (s *Service) Categories(ctx context.Context) ([]domain.Category, error) {
	return cached(ctx, s, "categories", func() ([]domain.Category, error) { return s.Repo.Categories(ctx) })
}

var countryRe = regexp.MustCompile(`^[A-Z]{2}$`)

func (s *Service) Operators(ctx context.Context, country string) ([]domain.Operator, error) {
	if country == "" {
		country = "AF"
	}
	if !countryRe.MatchString(country) {
		return nil, apperr.Validation("invalid country", map[string]any{"country": "ISO 3166-1 alpha-2, e.g. AF"})
	}
	return cached(ctx, s, "operators:"+country, func() ([]domain.Operator, error) { return s.Repo.Operators(ctx, country) })
}

// DetectOperator finds the operator serving an Afghan mobile number.
func (s *Service) DetectOperator(ctx context.Context, raw string) (domain.Operator, error) {
	msisdn, err := domain.NormalizeMSISDN(raw)
	if err != nil {
		detections.WithLabelValues("invalid").Inc()
		return domain.Operator{}, errInvalidMSISDN()
	}
	ops, err := s.Operators(ctx, "AF")
	if err != nil {
		return domain.Operator{}, err
	}
	op, err := domain.DetectOperator(ops, msisdn)
	if err != nil {
		detections.WithLabelValues("not_detected").Inc()
		return domain.Operator{}, errOperatorNotDetected()
	}
	detections.WithLabelValues("detected").Inc()
	return op, nil
}

// ListInput is a public product listing request.
type ListInput struct {
	OperatorCode string
	Type         string
	Cursor       string
	Limit        int
}

type Page struct {
	Items      []domain.Product
	NextCursor *string
}

// ListProducts returns published products ordered by price, a page at a time.
func (s *Service) ListProducts(ctx context.Context, in ListInput) (Page, error) {
	if in.Limit == 0 {
		in.Limit = DefaultLimit
	}
	details := map[string]any{}
	if in.Limit < 1 || in.Limit > MaxLimit {
		details["limit"] = fmt.Sprintf("must be 1..%d", MaxLimit)
	}
	if in.Type != "" && in.Type != domain.TypeAirtime && in.Type != domain.TypeDataBundle {
		details["type"] = "must be airtime or data_bundle"
	}
	after, err := decodeCursor(in.Cursor)
	if err != nil {
		details["cursor"] = "invalid cursor"
	}
	if len(details) > 0 {
		return Page{}, apperr.Validation("invalid query", details)
	}
	in.OperatorCode = strings.ToUpper(in.OperatorCode)
	key := fmt.Sprintf("products:op=%s:type=%s:after=%s:limit=%d", in.OperatorCode, in.Type, in.Cursor, in.Limit)
	return cached(ctx, s, key, func() (Page, error) {
		items, err := s.Repo.ListProducts(ctx, ProductFilter{
			OperatorCode: in.OperatorCode, Type: in.Type, PublishedOnly: true, After: after, Limit: in.Limit,
		})
		if err != nil {
			return Page{}, err
		}
		page := Page{Items: items}
		if len(items) > in.Limit {
			page.Items = items[:in.Limit]
			last := page.Items[in.Limit-1]
			c := encodeCursor(Cursor{FaceValue: last.FaceValue.Amount, ID: last.ID})
			page.NextCursor = &c
		}
		if page.Items == nil {
			page.Items = []domain.Product{}
		}
		return page, nil
	})
}

// Product returns a published product.
func (s *Service) Product(ctx context.Context, id uuid.UUID) (domain.Product, error) {
	return cached(ctx, s, "product:"+id.String(), func() (domain.Product, error) {
		p, err := s.Repo.Product(ctx, id, true)
		if err != nil {
			return domain.Product{}, err
		}
		if p == nil {
			return domain.Product{}, errProductNotFound()
		}
		return *p, nil
	})
}

// ---- internal (service tokens) ------------------------------------------------

// ProductAnyStatus returns a product in any status (admin, order-service).
func (s *Service) ProductAnyStatus(ctx context.Context, id uuid.UUID) (domain.Product, error) {
	p, err := s.Repo.Product(ctx, id, false)
	if err != nil {
		return domain.Product{}, err
	}
	if p == nil {
		return domain.Product{}, errProductNotFound()
	}
	return *p, nil
}

// checkRefs validates the product's operator and category and normalizes it.
func (s *Service) checkRefs(ctx context.Context, p *domain.Product) error {
	op, err := s.Repo.OperatorByID(ctx, p.OperatorID)
	if err != nil {
		return err
	}
	if op == nil {
		return apperr.BusinessRule(CodeOperatorNotFound, "operator does not exist")
	}
	ok, err := s.Repo.CategoryExists(ctx, p.CategoryID)
	if err != nil {
		return err
	}
	if !ok {
		return apperr.BusinessRule(CodeCategoryNotFound, "category does not exist")
	}
	if err := p.Normalize(*op); err != nil {
		return fieldErrors(err)
	}
	p.OperatorCode = op.Code
	return nil
}

func (s *Service) CreateProduct(ctx context.Context, p domain.Product) (domain.Product, error) {
	if err := s.checkRefs(ctx, &p); err != nil {
		return domain.Product{}, err
	}
	now := s.now().UTC()
	p.ID, p.Version, p.CreatedAt, p.UpdatedAt = uuid.New(), 1, now, now
	if err := s.Repo.CreateProduct(ctx, &p); err != nil {
		if errors.Is(err, ErrDuplicateCode) {
			return domain.Product{}, errDuplicateCode()
		}
		return domain.Product{}, err
	}
	s.invalidate(ctx)
	s.Log.InfoContext(ctx, "product created", "product_id", p.ID, "code", p.Code, "status", p.Status)
	return p, nil
}

// UpdateProduct replaces a product's fields and status (PUT semantics).
func (s *Service) UpdateProduct(ctx context.Context, id uuid.UUID, in domain.Product) (domain.Product, error) {
	if err := s.checkRefs(ctx, &in); err != nil {
		return domain.Product{}, err
	}
	var from string
	updated, err := s.Repo.UpdateProduct(ctx, id, func(cur domain.Product) (domain.Product, error) {
		if !domain.CanTransition(cur.Status, in.Status) {
			return domain.Product{}, apperr.InvalidTransition(cur.Status, in.Status)
		}
		from = cur.Status
		in.ID, in.CreatedAt, in.Version, in.UpdatedAt = cur.ID, cur.CreatedAt, cur.Version+1, s.now().UTC()
		return in, nil
	})
	if err != nil {
		if errors.Is(err, ErrDuplicateCode) {
			return domain.Product{}, errDuplicateCode()
		}
		return domain.Product{}, err
	}
	if updated == nil {
		return domain.Product{}, errProductNotFound()
	}
	s.invalidate(ctx)
	s.Log.InfoContext(ctx, "product updated", "product_id", id, "from_status", from, "to_status", updated.Status, "version", updated.Version)
	return *updated, nil
}

func (s *Service) ProviderMappings(ctx context.Context, productID uuid.UUID) ([]domain.ProviderMapping, error) {
	if _, err := s.ProductAnyStatus(ctx, productID); err != nil {
		return nil, err
	}
	return s.Repo.ProviderMappings(ctx, productID)
}

func (s *Service) ReplaceProviderMappings(ctx context.Context, productID uuid.UUID, ms []domain.ProviderMapping) ([]domain.ProviderMapping, error) {
	if err := domain.ValidateMappings(ms); err != nil {
		return nil, fieldErrors(err)
	}
	if _, err := s.ProductAnyStatus(ctx, productID); err != nil {
		return nil, err
	}
	if err := s.Repo.ReplaceProviderMappings(ctx, productID, ms); err != nil {
		return nil, err
	}
	s.Log.InfoContext(ctx, "provider mappings replaced", "product_id", productID, "count", len(ms))
	return s.Repo.ProviderMappings(ctx, productID)
}

// ---- cursor -------------------------------------------------------------------

func encodeCursor(c Cursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.FaceValue, 10) + ":" + c.ID.String()))
}

func decodeCursor(s string) (*Cursor, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	fv, id, ok := strings.Cut(string(b), ":")
	if !ok {
		return nil, errors.New("malformed cursor")
	}
	n, err := strconv.ParseInt(fv, 10, 64)
	if err != nil {
		return nil, err
	}
	u, err := uuid.Parse(id)
	if err != nil {
		return nil, err
	}
	return &Cursor{FaceValue: n, ID: u}, nil
}
