-- catalog-service schema: categories, operators, products, provider mappings.
CREATE TABLE categories (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    slug       text NOT NULL UNIQUE,
    name_fa    text NOT NULL,
    name_prs   text NOT NULL,
    name_en    text NOT NULL,
    parent_id  uuid REFERENCES categories (id),
    sort_order int  NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE operators (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    code            text NOT NULL UNIQUE,
    name            text NOT NULL,
    country_code    char(2) NOT NULL,
    -- E.164 prefixes, e.g. {+9379,+9372}; detection uses the longest match.
    msisdn_prefixes text[] NOT NULL CHECK (cardinality(msisdn_prefixes) > 0),
    logo_url        text,
    active          boolean NOT NULL DEFAULT true,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE products (
    id            uuid PRIMARY KEY,
    code          text NOT NULL UNIQUE,
    category_id   uuid NOT NULL REFERENCES categories (id),
    operator_id   uuid NOT NULL REFERENCES operators (id),
    type          text NOT NULL CHECK (type IN ('airtime', 'data_bundle')),
    name_fa       text NOT NULL,
    name_prs      text NOT NULL,
    name_en       text NOT NULL,
    -- Money: smallest unit of face_currency (ADR-0004); never float.
    face_value    bigint  NOT NULL CHECK (face_value > 0),
    face_currency char(3) NOT NULL CHECK (face_currency IN ('IRR', 'AFN', 'USD')),
    data_mb       integer CHECK (data_mb > 0),
    validity_days integer CHECK (validity_days > 0),
    status        text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'published', 'archived')),
    attributes    jsonb NOT NULL DEFAULT '{}'::jsonb,
    version       integer NOT NULL DEFAULT 1,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    CHECK ((type = 'airtime' AND data_mb IS NULL)
        OR (type = 'data_bundle' AND data_mb IS NOT NULL AND validity_days IS NOT NULL))
);
-- Public listing: published products ordered by price (keyset pagination).
CREATE INDEX products_listing_idx ON products (status, face_value, id);
CREATE INDEX products_operator_idx ON products (operator_id, type);

-- Reference data only: provider selection logic lives in provider-engine.
CREATE TABLE product_provider_map (
    product_id    uuid NOT NULL REFERENCES products (id) ON DELETE CASCADE,
    provider_code text NOT NULL,
    provider_sku  text NOT NULL,
    priority      integer NOT NULL DEFAULT 100,
    active        boolean NOT NULL DEFAULT true,
    PRIMARY KEY (product_id, provider_code)
);
