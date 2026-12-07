-- pricing-service schema: FX rates, pricing rules, single-use quotes.

-- Append-only: a new rate supersedes older ones; rows are never updated.
CREATE TABLE fx_rates (
    id          uuid PRIMARY KEY,
    base        char(3) NOT NULL CHECK (base IN ('IRR', 'AFN', 'USD')),
    quote       char(3) NOT NULL CHECK (quote IN ('IRR', 'AFN', 'USD')),
    rate        numeric(20, 8) NOT NULL CHECK (rate > 0),
    source      text NOT NULL CHECK (source <> ''),
    recorded_at timestamptz NOT NULL DEFAULT now(),
    valid_from  timestamptz NOT NULL,
    valid_until timestamptz NOT NULL,
    created_by  text NOT NULL,
    CHECK (base <> quote),
    CHECK (valid_until > valid_from)
);
CREATE INDEX fx_rates_pair_idx ON fx_rates (base, quote, recorded_at DESC);

CREATE TABLE pricing_rules (
    id           uuid PRIMARY KEY,
    scope        text NOT NULL CHECK (scope IN ('global', 'country', 'operator', 'product')),
    scope_ref    text,
    margin_bps   integer NOT NULL CHECK (margin_bps BETWEEN 0 AND 10000),
    discount_bps integer NOT NULL DEFAULT 0 CHECK (discount_bps BETWEEN 0 AND 10000),
    fixed_fee    bigint CHECK (fixed_fee >= 0),
    fee_currency char(3) CHECK (fee_currency IN ('IRR', 'AFN', 'USD')),
    priority     integer NOT NULL DEFAULT 100,
    active       boolean NOT NULL DEFAULT true,
    valid_from   timestamptz NOT NULL,
    valid_until  timestamptz,
    created_by   text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    CHECK ((scope = 'global') = (scope_ref IS NULL)),
    CHECK ((fixed_fee IS NULL) = (fee_currency IS NULL)),
    CHECK (valid_until IS NULL OR valid_until > valid_from)
);

-- A quote snapshots the product, the rate and the full computation. It is
-- consumed at most once, by one order.
CREATE TABLE quotes (
    id                   uuid PRIMARY KEY,
    user_id              uuid NOT NULL,
    product_id           uuid NOT NULL,
    product              jsonb NOT NULL,
    face_value           bigint NOT NULL,
    face_currency        char(3) NOT NULL,
    pay_amount           bigint NOT NULL CHECK (pay_amount > 0),
    pay_currency         char(3) NOT NULL,
    fx_rate_id           uuid NOT NULL REFERENCES fx_rates (id),
    fx_rate              numeric(20, 8) NOT NULL,
    rule_id              uuid REFERENCES pricing_rules (id),
    breakdown            jsonb NOT NULL,
    expires_at           timestamptz NOT NULL,
    consumed_at          timestamptz,
    consumed_by_order_id uuid UNIQUE,
    created_at           timestamptz NOT NULL DEFAULT now(),
    CHECK ((consumed_at IS NULL) = (consumed_by_order_id IS NULL))
);
CREATE INDEX quotes_user_idx ON quotes (user_id, created_at DESC);
