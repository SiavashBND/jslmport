// Package app holds catalog use cases. It depends on ports, not on Postgres,
// Redis or HTTP.
package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/catalog-service/internal/domain"
)

// Cursor is the keyset position of a product listing (ordered by face value, id).
type Cursor struct {
	FaceValue int64
	ID        uuid.UUID
}

// ProductFilter selects products. Limit is the page size; repositories
// return up to Limit+1 rows so the caller can tell whether a next page exists.
type ProductFilter struct {
	OperatorCode  string
	Type          string
	PublishedOnly bool // also hides products of inactive operators
	After         *Cursor
	Limit         int
}

type Repository interface {
	Categories(ctx context.Context) ([]domain.Category, error)
	CategoryExists(ctx context.Context, id uuid.UUID) (bool, error)
	// Operators returns the active operators of a country.
	Operators(ctx context.Context, country string) ([]domain.Operator, error)
	OperatorByID(ctx context.Context, id uuid.UUID) (*domain.Operator, error)

	ListProducts(ctx context.Context, f ProductFilter) ([]domain.Product, error)
	// Product returns nil when absent (or not public when publishedOnly).
	Product(ctx context.Context, id uuid.UUID, publishedOnly bool) (*domain.Product, error)
	// CreateProduct returns ErrDuplicateCode when the code is taken.
	CreateProduct(ctx context.Context, p *domain.Product) error
	// UpdateProduct locks the product, calls fn with its current state and
	// stores the result, all in one transaction. Returns nil, nil when absent.
	UpdateProduct(ctx context.Context, id uuid.UUID, fn func(cur domain.Product) (domain.Product, error)) (*domain.Product, error)

	ProviderMappings(ctx context.Context, productID uuid.UUID) ([]domain.ProviderMapping, error)
	ReplaceProviderMappings(ctx context.Context, productID uuid.UUID, ms []domain.ProviderMapping) error
}

// Cache stores public read models. Invalidate drops every cached entry
// (generation bump), so writers never need to know which keys exist.
// Get returns the resolved key to pass to Set after a miss.
type Cache interface {
	Get(ctx context.Context, key string, dst any) (resolved string, hit bool, err error)
	Set(ctx context.Context, resolved string, v any) error
	Invalidate(ctx context.Context) error
}
