-- provider-engine schema (ADR-0012). One top-up per order, at most one live
-- request to a supplier at a time, every request recorded before it is sent.
-- Money is BIGINT in minor units + ISO 4217 code (ADR-0004).

CREATE TABLE supplier_orders (
    id                 uuid PRIMARY KEY,
    -- One supplier order per platform order, for its whole life.
    order_id           uuid NOT NULL UNIQUE,
    product_id         uuid NOT NULL,
    operator_code      text NOT NULL,
    recipient_msisdn   text NOT NULL CHECK (recipient_msisdn ~ '^\+937[0-9]{8}$'),
    face_amount        bigint NOT NULL CHECK (face_amount > 0),
    face_currency      char(3) NOT NULL CHECK (face_currency IN ('IRR', 'AFN', 'USD')),
    status             text NOT NULL CHECK (status IN ('accepted', 'processing', 'unknown', 'needs_review', 'succeeded', 'failed')),
    provider_code      text,
    provider_reference text,
    error_code         text,
    error_retryable    boolean,
    error_message      text,
    correlation_id     text NOT NULL,
    -- Hash of (product, recipient, face value): the same order can never be
    -- re-submitted with other details.
    request_hash       text NOT NULL,
    version            integer NOT NULL DEFAULT 1,
    created_at         timestamptz NOT NULL,
    updated_at         timestamptz NOT NULL
);
CREATE INDEX supplier_orders_status_idx ON supplier_orders (status, updated_at);

-- Every request to a supplier. A row is written as 'pending' and committed,
-- then marked 'sent' and committed, before the supplier is called: after a
-- crash nothing is ever sent twice, a 'sent' row is resolved by asking the
-- supplier for its status.
CREATE TABLE provider_requests (
    id                    uuid PRIMARY KEY,
    supplier_order_id     uuid NOT NULL REFERENCES supplier_orders (id),
    order_id              uuid NOT NULL,
    provider_code         text NOT NULL,
    provider_sku          text NOT NULL,
    attempt               integer NOT NULL CHECK (attempt >= 1),
    request_ref           text NOT NULL UNIQUE,
    status                text NOT NULL CHECK (status IN ('pending', 'sent', 'processing', 'unknown', 'needs_review', 'succeeded', 'failed')),
    -- true when the request provably never reached the supplier.
    not_sent              boolean NOT NULL DEFAULT false,
    provider_reference    text,
    normalized_error      text CHECK (normalized_error IN ('INVALID_MSISDN', 'OPERATOR_UNAVAILABLE', 'INSUFFICIENT_PROVIDER_BALANCE', 'PRODUCT_UNAVAILABLE', 'TIMEOUT', 'DUPLICATE', 'UNKNOWN')),
    retryable             boolean,
    error_message         text,
    delivered_amount      bigint,
    raw_response_redacted jsonb,
    latency_ms            integer,
    requested_by          text NOT NULL,
    version               integer NOT NULL DEFAULT 1,
    polls                 integer NOT NULL DEFAULT 0,
    not_found_count       integer NOT NULL DEFAULT 0,
    next_poll_at          timestamptz,
    escalated_at          timestamptz,
    sent_at               timestamptz,
    completed_at          timestamptz,
    created_at            timestamptz NOT NULL,
    updated_at            timestamptz NOT NULL,
    UNIQUE (supplier_order_id, attempt)
);
-- At most one request per order that is not a confirmed failure: a second
-- request can only exist after the first one definitively failed, and never
-- after a success. Enforced by the database, not only by the code.
CREATE UNIQUE INDEX provider_requests_one_live_uidx ON provider_requests (supplier_order_id) WHERE status <> 'failed';
CREATE INDEX provider_requests_dispatch_idx ON provider_requests (created_at) WHERE status = 'pending';
CREATE INDEX provider_requests_poll_idx ON provider_requests (next_poll_at) WHERE status IN ('sent', 'processing', 'unknown');
CREATE INDEX provider_requests_created_idx ON provider_requests (created_at);

CREATE TABLE provider_health (
    provider_code text PRIMARY KEY,
    healthy       boolean NOT NULL,
    last_error    text,
    checked_at    timestamptz NOT NULL
);

-- Raw supplier callbacks. A callback never decides anything by itself: it
-- only triggers a status query to the supplier.
CREATE TABLE provider_callbacks (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    provider_code   text NOT NULL,
    request_ref     text,
    payload         jsonb NOT NULL,
    signature_valid boolean NOT NULL,
    remote_ip       text,
    received_at     timestamptz NOT NULL
);

-- Nightly reconciliation of our records against the supplier's.
CREATE TABLE reconciliation_runs (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    window_from timestamptz NOT NULL,
    window_to   timestamptz NOT NULL,
    -- 'schedule' (nightly) or 'manual' (admin).
    trigger     text NOT NULL CHECK (trigger IN ('schedule', 'manual')),
    started_by  text NOT NULL,
    started_at  timestamptz NOT NULL,
    finished_at timestamptz,
    checked     integer NOT NULL DEFAULT 0,
    mismatches  integer NOT NULL DEFAULT 0,
    errors      integer NOT NULL DEFAULT 0
);
-- One nightly run per day, even with several replicas.
CREATE UNIQUE INDEX reconciliation_runs_nightly_uidx ON reconciliation_runs (window_from) WHERE trigger = 'schedule';
CREATE TABLE reconciliation_mismatches (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id      bigint NOT NULL REFERENCES reconciliation_runs (id),
    request_id  uuid NOT NULL,
    request_ref text NOT NULL,
    provider_code text NOT NULL,
    kind        text NOT NULL,
    ours        text NOT NULL,
    theirs      text NOT NULL,
    details     jsonb NOT NULL DEFAULT '{}',
    created_at  timestamptz NOT NULL
);
CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME USING ERRCODE = 'insufficient_privilege';
END $$;
CREATE TRIGGER reconciliation_mismatches_append_only BEFORE UPDATE OR DELETE ON reconciliation_mismatches
    FOR EACH ROW EXECUTE FUNCTION forbid_change();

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

-- Mock supplier (dev and tests only; never used when ENVIRONMENT=prod).
-- It plays the supplier's own system, so it keeps its own records.
CREATE SCHEMA mockprov;
CREATE TABLE mockprov.orders (
    provider_code    text NOT NULL,
    request_ref      text NOT NULL,
    msisdn           text NOT NULL,
    sku              text NOT NULL,
    face_amount      bigint NOT NULL,
    face_currency    char(3) NOT NULL,
    delivered_amount bigint NOT NULL,
    status           text NOT NULL CHECK (status IN ('processing', 'succeeded', 'failed')),
    error_code       text,
    reference        text NOT NULL,
    complete_at      timestamptz NOT NULL,
    created_at       timestamptz NOT NULL,
    PRIMARY KEY (provider_code, request_ref)
);
