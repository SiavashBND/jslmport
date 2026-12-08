-- order-service schema: orders, their status history, outbox, consumer dedup
-- and idempotency records. Money is BIGINT in minor units + ISO 4217 code.

CREATE SEQUENCE order_no_seq;

CREATE TABLE orders (
    id                  uuid PRIMARY KEY,
    order_no            text NOT NULL UNIQUE,
    user_id             uuid NOT NULL,
    status              text NOT NULL CHECK (status IN ('Created', 'AwaitingPayment', 'Paid', 'Processing', 'Completed', 'Cancelled', 'PaymentFailed', 'SupplierFailed', 'RefundPending', 'Refunded')),
    product_snapshot    jsonb NOT NULL,
    price_snapshot      jsonb NOT NULL,
    recipient_msisdn    text NOT NULL CHECK (recipient_msisdn ~ '^\+937[0-9]{8}$'),
    pay_amount          bigint NOT NULL CHECK (pay_amount > 0),
    pay_currency        char(3) NOT NULL CHECK (pay_currency IN ('IRR', 'AFN', 'USD')),
    payment_id          uuid,
    provider_request_id uuid,
    failure_reason      text,
    correlation_id      text NOT NULL,
    idempotency_key     text NOT NULL,
    version             integer NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_at          timestamptz NOT NULL,
    updated_at          timestamptz NOT NULL,
    UNIQUE (user_id, idempotency_key)
);
-- A quote is consumed by exactly one order (pricing enforces it too).
CREATE UNIQUE INDEX orders_quote_uidx ON orders ((price_snapshot->>'quote_id'));
CREATE INDEX orders_user_created_idx ON orders (user_id, created_at DESC, id DESC);
CREATE INDEX orders_created_idx ON orders (created_at DESC, id DESC);
CREATE INDEX orders_status_updated_idx ON orders (status, updated_at);

-- Append-only: one row per status change.
CREATE TABLE order_status_history (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    order_id    uuid NOT NULL REFERENCES orders (id),
    from_status text CHECK (from_status IN ('Created', 'AwaitingPayment', 'Paid', 'Processing', 'Completed', 'Cancelled', 'PaymentFailed', 'SupplierFailed', 'RefundPending', 'Refunded')),
    to_status   text NOT NULL CHECK (to_status IN ('Created', 'AwaitingPayment', 'Paid', 'Processing', 'Completed', 'Cancelled', 'PaymentFailed', 'SupplierFailed', 'RefundPending', 'Refunded')),
    reason      text,
    actor       text NOT NULL CHECK (actor IN ('system', 'user', 'admin')),
    actor_id    text,
    created_at  timestamptz NOT NULL
);
CREATE INDEX order_status_history_order_idx ON order_status_history (order_id, id);

CREATE TABLE IF NOT EXISTS outbox (
    id           uuid        PRIMARY KEY,
    aggregate_id text        NOT NULL,
    event_type   text        NOT NULL,
    routing_key  text        NOT NULL,
    payload      jsonb       NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz,
    attempts     int         NOT NULL DEFAULT 0,
    last_error   text
);
CREATE INDEX IF NOT EXISTS outbox_unpublished_idx ON outbox (created_at) WHERE published_at IS NULL;

CREATE TABLE IF NOT EXISTS processed_events (
    event_id     uuid        PRIMARY KEY,
    event_type   text        NOT NULL,
    consumer     text        NOT NULL,
    processed_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS idempotency_keys (
    scope         text        NOT NULL,
    key           text        NOT NULL,
    request_hash  text        NOT NULL,
    completed     boolean     NOT NULL DEFAULT false,
    status_code   int,
    content_type  text,
    response_body bytea,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    PRIMARY KEY (scope, key)
);
CREATE INDEX IF NOT EXISTS idempotency_keys_expires_at_idx ON idempotency_keys (expires_at);
