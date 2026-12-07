package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/catalog-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/money"
)

// fakeRepo is an in-memory Repository counting product listings.
type fakeRepo struct {
	Repository
	ops      []domain.Operator
	products map[uuid.UUID]domain.Product
	lists    int
}

func (f *fakeRepo) Operators(context.Context, string) ([]domain.Operator, error) { return f.ops, nil }
func (f *fakeRepo) OperatorByID(_ context.Context, id uuid.UUID) (*domain.Operator, error) {
	for _, o := range f.ops {
		if o.ID == id {
			return &o, nil
		}
	}
	return nil, nil
}
func (f *fakeRepo) CategoryExists(context.Context, uuid.UUID) (bool, error) { return true, nil }
func (f *fakeRepo) ListProducts(context.Context, ProductFilter) ([]domain.Product, error) {
	f.lists++
	out := []domain.Product{}
	for _, p := range f.products {
		if p.Status == domain.StatusPublished {
			out = append(out, p)
		}
	}
	return out, nil
}
func (f *fakeRepo) CreateProduct(_ context.Context, p *domain.Product) error {
	for _, q := range f.products {
		if q.Code == p.Code {
			return ErrDuplicateCode
		}
	}
	f.products[p.ID] = *p
	return nil
}

// memCache mimics the Redis cache, including generation-based invalidation.
type memCache struct {
	gen  int
	data map[string][]byte
	fail bool
}

func (m *memCache) Get(_ context.Context, k string, dst any) (string, bool, error) {
	if m.fail {
		return "", false, errors.New("redis down")
	}
	key := string(rune('0'+m.gen)) + k
	b, ok := m.data[key]
	if !ok {
		return key, false, nil
	}
	return key, true, json.Unmarshal(b, dst)
}
func (m *memCache) Set(_ context.Context, key string, v any) error {
	b, _ := json.Marshal(v)
	m.data[key] = b
	return nil
}
func (m *memCache) Invalidate(context.Context) error { m.gen++; return nil }

func newSvc() (*Service, *fakeRepo, *memCache) {
	op := domain.Operator{ID: uuid.New(), Code: "ROSHAN", CountryCode: "AF", MSISDNPrefixes: []string{"+9379"}, Active: true}
	repo := &fakeRepo{ops: []domain.Operator{op}, products: map[uuid.UUID]domain.Product{}}
	cache := &memCache{data: map[string][]byte{}}
	return &Service{Repo: repo, Cache: cache, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, repo, cache
}

func airtime(op uuid.UUID, code string) domain.Product {
	return domain.Product{
		Code: code, OperatorID: op, CategoryID: uuid.New(), Type: domain.TypeAirtime, Status: domain.StatusPublished,
		Names: domain.Names{FA: "x", PRS: "x", EN: "x"}, FaceValue: money.Money{Amount: 100, Currency: "AFN"},
	}
}

func TestListingIsCachedAndInvalidatedOnWrite(t *testing.T) {
	s, repo, _ := newSvc()
	ctx := context.Background()
	opID := repo.ops[0].ID
	if _, err := s.CreateProduct(ctx, airtime(opID, "A-1")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		page, err := s.ListProducts(ctx, ListInput{})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("list: %v %v", page, err)
		}
	}
	if repo.lists != 1 {
		t.Fatalf("db hit %d times, want 1 (cached)", repo.lists)
	}
	if _, err := s.CreateProduct(ctx, airtime(opID, "A-2")); err != nil {
		t.Fatal(err)
	}
	page, _ := s.ListProducts(ctx, ListInput{})
	if len(page.Items) != 2 || repo.lists != 2 {
		t.Fatalf("after write: items=%d lists=%d", len(page.Items), repo.lists)
	}
	if _, err := s.CreateProduct(ctx, airtime(opID, "A-2")); apperr.From(err).Code != apperr.CodeConflict {
		t.Fatalf("duplicate: %v", err)
	}
}

func TestCacheOutageFallsBackToDatabase(t *testing.T) {
	s, repo, cache := newSvc()
	cache.fail = true
	if _, err := s.ListProducts(context.Background(), ListInput{}); err != nil {
		t.Fatalf("cache outage must not fail reads: %v", err)
	}
	if repo.lists != 1 {
		t.Fatal("expected a database read")
	}
}

func TestDetectAndValidation(t *testing.T) {
	s, _, _ := newSvc()
	ctx := context.Background()
	if op, err := s.DetectOperator(ctx, "0791234567"); err != nil || op.Code != "ROSHAN" {
		t.Fatalf("detect: %v %v", op, err)
	}
	if _, err := s.DetectOperator(ctx, "+93701234567"); apperr.From(err).Code != CodeOperatorNotDetected {
		t.Fatalf("not detected: %v", err)
	}
	if _, err := s.DetectOperator(ctx, "hello"); apperr.From(err).Code != apperr.CodeValidation {
		t.Fatalf("invalid: %v", err)
	}
	for _, in := range []ListInput{{Limit: 101}, {Type: "voucher"}, {Cursor: "%%"}} {
		if _, err := s.ListProducts(ctx, in); apperr.From(err).Code != apperr.CodeValidation {
			t.Errorf("%+v: %v", in, err)
		}
	}
	if _, err := s.Operators(ctx, "af"); apperr.From(err).Code != apperr.CodeValidation {
		t.Errorf("lowercase country: %v", err)
	}
	if _, err := s.CreateProduct(ctx, airtime(uuid.New(), "B-1")); apperr.From(err).Code != CodeOperatorNotFound {
		t.Errorf("unknown operator: %v", err)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	c := Cursor{FaceValue: 12345, ID: uuid.New()}
	got, err := decodeCursor(encodeCursor(c))
	if err != nil || *got != c {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := decodeCursor(""); got != nil || err != nil {
		t.Fatal("empty cursor")
	}
}
