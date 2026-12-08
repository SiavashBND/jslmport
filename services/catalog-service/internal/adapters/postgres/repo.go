// Package postgres implements app.Repository on the catalog database.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/siavashbnd/jslmport/services/catalog-service/internal/app"
	"github.com/siavashbnd/jslmport/services/catalog-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
)

type Repo struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

var _ app.Repository = (*Repo)(nil)

func (r *Repo) Categories(ctx context.Context) ([]domain.Category, error) {
	rows, err := r.pool.Query(ctx, `SELECT id, slug, name_fa, name_prs, name_ps, name_en, parent_id FROM categories ORDER BY sort_order, slug`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Category, error) {
		var c domain.Category
		err := row.Scan(&c.ID, &c.Slug, &c.Names.FA, &c.Names.PRS, &c.Names.PS, &c.Names.EN, &c.ParentID)
		return c, err
	})
}

func (r *Repo) CategoryExists(ctx context.Context, id uuid.UUID) (bool, error) {
	var ok bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM categories WHERE id = $1)`, id).Scan(&ok)
	return ok, err
}

const operatorCols = `id, code, name, country_code, msisdn_prefixes, coalesce(logo_url, ''), active, created_at`

func scanOperator(row pgx.Row) (domain.Operator, error) {
	var o domain.Operator
	err := row.Scan(&o.ID, &o.Code, &o.Name, &o.CountryCode, &o.MSISDNPrefixes, &o.LogoURL, &o.Active, &o.CreatedAt)
	return o, err
}

func (r *Repo) Operators(ctx context.Context, country string) ([]domain.Operator, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+operatorCols+` FROM operators WHERE country_code = $1 AND active ORDER BY code`, country)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Operator, error) { return scanOperator(row) })
}

func (r *Repo) OperatorByID(ctx context.Context, id uuid.UUID) (*domain.Operator, error) {
	o, err := scanOperator(r.pool.QueryRow(ctx, `SELECT `+operatorCols+` FROM operators WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

const productCols = `p.id, p.code, p.category_id, p.operator_id, o.code, p.type, p.name_fa, p.name_prs, p.name_ps, p.name_en,
	p.face_value, p.face_currency, p.data_mb, p.validity_days, p.status, p.attributes, p.version, p.created_at, p.updated_at`

func scanProduct(row pgx.Row) (domain.Product, error) {
	var p domain.Product
	var attrs []byte
	err := row.Scan(&p.ID, &p.Code, &p.CategoryID, &p.OperatorID, &p.OperatorCode, &p.Type,
		&p.Names.FA, &p.Names.PRS, &p.Names.PS, &p.Names.EN, &p.FaceValue.Amount, &p.FaceValue.Currency,
		&p.DataMB, &p.ValidityDays, &p.Status, &attrs, &p.Version, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return p, err
	}
	err = json.Unmarshal(attrs, &p.Attributes)
	return p, err
}

func (r *Repo) ListProducts(ctx context.Context, f app.ProductFilter) ([]domain.Product, error) {
	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if f.PublishedOnly {
		where = append(where, "p.status = 'published'", "o.active")
	}
	if f.OperatorCode != "" {
		where = append(where, "o.code = "+arg(f.OperatorCode))
	}
	if f.Type != "" {
		where = append(where, "p.type = "+arg(f.Type))
	}
	if f.After != nil {
		where = append(where, "(p.face_value, p.id) > ("+arg(f.After.FaceValue)+", "+arg(f.After.ID)+")")
	}
	q := `SELECT ` + productCols + ` FROM products p JOIN operators o ON o.id = p.operator_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY p.face_value, p.id LIMIT " + arg(f.Limit+1)
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Product, error) { return scanProduct(row) })
}

func (r *Repo) Product(ctx context.Context, id uuid.UUID, publishedOnly bool) (*domain.Product, error) {
	return productByID(ctx, r.pool, id, publishedOnly, false)
}

func productByID(ctx context.Context, db pgxutil.DBTX, id uuid.UUID, publishedOnly, forUpdate bool) (*domain.Product, error) {
	q := `SELECT ` + productCols + ` FROM products p JOIN operators o ON o.id = p.operator_id WHERE p.id = $1`
	if publishedOnly {
		q += ` AND p.status = 'published' AND o.active`
	}
	if forUpdate {
		q += ` FOR UPDATE OF p`
	}
	p, err := scanProduct(db.QueryRow(ctx, q, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (r *Repo) CreateProduct(ctx context.Context, p *domain.Product) error {
	attrs, err := json.Marshal(p.Attributes)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO products
		(id, code, category_id, operator_id, type, name_fa, name_prs, name_en, face_value, face_currency,
		 data_mb, validity_days, status, attributes, version, created_at, updated_at, name_ps)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
		p.ID, p.Code, p.CategoryID, p.OperatorID, p.Type, p.Names.FA, p.Names.PRS, p.Names.EN,
		p.FaceValue.Amount, p.FaceValue.Currency, p.DataMB, p.ValidityDays, p.Status, attrs,
		p.Version, p.CreatedAt, p.UpdatedAt, p.Names.PS)
	if pgxutil.IsUniqueViolation(err) {
		return app.ErrDuplicateCode
	}
	return err
}

func (r *Repo) UpdateProduct(ctx context.Context, id uuid.UUID, fn func(domain.Product) (domain.Product, error)) (*domain.Product, error) {
	var out *domain.Product
	err := pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		cur, err := productByID(ctx, tx, id, false, true)
		if err != nil || cur == nil {
			return err
		}
		next, err := fn(*cur)
		if err != nil {
			return err
		}
		attrs, err := json.Marshal(next.Attributes)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE products SET
			code=$2, category_id=$3, operator_id=$4, type=$5, name_fa=$6, name_prs=$7, name_en=$8,
			face_value=$9, face_currency=$10, data_mb=$11, validity_days=$12, status=$13, attributes=$14,
			version=$15, updated_at=$16, name_ps=$18
			WHERE id=$1 AND version=$17`,
			id, next.Code, next.CategoryID, next.OperatorID, next.Type, next.Names.FA, next.Names.PRS, next.Names.EN,
			next.FaceValue.Amount, next.FaceValue.Currency, next.DataMB, next.ValidityDays, next.Status, attrs,
			next.Version, next.UpdatedAt, cur.Version, next.Names.PS)
		if pgxutil.IsUniqueViolation(err) {
			return app.ErrDuplicateCode
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("product changed concurrently despite row lock")
		}
		out = &next
		return nil
	})
	return out, err
}

func (r *Repo) ProviderMappings(ctx context.Context, productID uuid.UUID) ([]domain.ProviderMapping, error) {
	rows, err := r.pool.Query(ctx, `SELECT provider_code, provider_sku, priority, active
		FROM product_provider_map WHERE product_id = $1 ORDER BY priority, provider_code`, productID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.ProviderMapping, error) {
		var m domain.ProviderMapping
		err := row.Scan(&m.ProviderCode, &m.ProviderSKU, &m.Priority, &m.Active)
		return m, err
	})
}

func (r *Repo) ReplaceProviderMappings(ctx context.Context, productID uuid.UUID, ms []domain.ProviderMapping) error {
	return pgxutil.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		// Lock the product so concurrent replacements serialize.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM products WHERE id = $1 FOR UPDATE`, productID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM product_provider_map WHERE product_id = $1`, productID); err != nil {
			return err
		}
		for _, m := range ms {
			if _, err := tx.Exec(ctx, `INSERT INTO product_provider_map (product_id, provider_code, provider_sku, priority, active)
				VALUES ($1,$2,$3,$4,$5)`, productID, m.ProviderCode, m.ProviderSKU, m.Priority, m.Active); err != nil {
				return err
			}
		}
		return nil
	})
}
