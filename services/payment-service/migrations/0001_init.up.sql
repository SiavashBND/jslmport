-- payment-service schema: payment intents, every call to a gateway, raw
-- callbacks, refunds, outbox, consumer dedup and idempotency records.
-- Money is BIGINT in minor units + ISO 4217 code (ADR-0004).

CREATE TABLE payment_intents (
    id                uuid PRIMARY KEY,
    -- One intent per order: a failed or expired payment ends the order too.
    order_id          uuid NOT NULL UNIQUE,
    user_id           uuid NOT NULL,
    amount            bigint NOT NULL CHECK (amount > 0),
    currency          char(3) NOT NULL CHECK (currency IN ('IRR', 'AFN', 'USD')),
    refunded_amount   bigint NOT NULL DEFAULT 0 CHECK (refunded_amount >= 0 AND refunded_amount <= amount),
    gateway           text NOT NULL,
    status            text NOT NULL CHECK (status IN ('created', 'redirected', 'succeeded', 'failed', 'expired', 'refunded', 'partially_refunded')),
    -- The gateway's session id (Zarinpal "Authority"); set once redirected.
    authority         text,
    redirect_url      text,
    return_url        text NOT NULL,
    gateway_reference text,
    failure_reason    text CHECK (failure_reason IN ('cancelled_by_user', 'declined', 'verify_failed', 'expired', 'gateway_error')),
    gateway_message   text,
    correlation_id    text NOT NULL,
    version           integer NOT NULL DEFAULT 1 CHECK (version >= 1),
    expires_at        timestamptz NOT NULL,
    created_at        timestamptz NOT NULL,
    updated_at        timestamptz NOT NULL,
    verified_at       timestamptz,
    UNIQUE (gateway, authority)
);
-- The verify job scans open intents by age.
CREATE INDEX payment_intents_open_idx ON payment_intents (updated_at) WHERE status IN ('created', 'redirected');

-- Append-only log of every call to a gateway (no card data is ever received).
CREATE TABLE payment_attempts (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    intent_id   uuid NOT NULL REFERENCES payment_intents (id),
    operation   text NOT NULL CHECK (operation IN ('create', 'verify', 'refund')),
    outcome     text NOT NULL,
    message     text,
    latency_ms  integer NOT NULL,
    created_at  timestamptz NOT NULL
);
CREATE INDEX payment_attempts_intent_idx ON payment_attempts (intent_id, id);

-- Every callback exactly as received, kept even when its signature is wrong.
CREATE TABLE gateway_callbacks (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    gateway         text NOT NULL,
    authority       text,
    intent_id       uuid REFERENCES payment_intents (id),
    payload         jsonb NOT NULL,
    signature_valid boolean NOT NULL,
    remote_ip       text,
    received_at     timestamptz NOT NULL
);
CREATE INDEX gateway_callbacks_intent_idx ON gateway_callbacks (intent_id);

CREATE TABLE refunds (
    id                uuid PRIMARY KEY,
    payment_id        uuid NOT NULL REFERENCES payment_intents (id),
    -- Caller's reference (Idempotency-Key / RefundRequested.refund_ref).
    refund_ref        text NOT NULL UNIQUE,
    amount            bigint NOT NULL CHECK (amount > 0),
    currency          char(3) NOT NULL,
    reason            text NOT NULL,
    status            text NOT NULL CHECK (status IN ('pending', 'completed', 'failed')),
    gateway_reference text,
    failure_reason    text,
    created_at        timestamptz NOT NULL,
    completed_at      timestamptz
);
CREATE INDEX refunds_payment_idx ON refunds (payment_id, created_at);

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

-- Dev/demo only: the simulated bank behind mockgateway keeps its own
-- sessions in a separate schema. Production never enables mockgateway.
CREATE SCHEMA mockgw;
CREATE TABLE mockgw.sessions (
    authority    text PRIMARY KEY,
    amount       bigint NOT NULL,
    currency     char(3) NOT NULL,
    callback_url text NOT NULL,
    description  text NOT NULL,
    status       text NOT NULL CHECK (status IN ('pending', 'paid', 'declined', 'cancelled')),
    reference    text,
    refunded     bigint NOT NULL DEFAULT 0,
    created_at   timestamptz NOT NULL,
    expires_at   timestamptz NOT NULL,
    paid_at      timestamptz
);
CREATE TABLE mockgw.refunds (
    refund_ref text PRIMARY KEY,
    authority  text NOT NULL REFERENCES mockgw.sessions (authority),
    amount     bigint NOT NULL,
    reference  text NOT NULL,
    created_at timestamptz NOT NULL
);
