-- M1.7: the saga between order, payment and provider-engine.

ALTER TABLE orders
    -- Payment held: the bank's success did not match this order (amount,
    -- payment or user). The order does not move until a person decides.
    ADD COLUMN held_reason        text,
    ADD COLUMN held_at            timestamptz,
    -- Top-up under review at provider-engine (outcome unknown or differs).
    ADD COLUMN supplier_review    text CHECK (supplier_review IN ('unknown', 'needs_review')),
    ADD COLUMN supplier_review_at timestamptz,
    -- Sending to provider-engine (Paid → Processing), retried on no answer.
    ADD COLUMN dispatch_attempts  int  NOT NULL DEFAULT 0,
    ADD COLUMN next_dispatch_at   timestamptz,
    ADD COLUMN dispatch_error     text,
    -- An admin retry accepted here whose hand-over to provider-engine is not
    -- confirmed yet; retry_count numbers the retries (idempotency keys).
    ADD COLUMN retry_pending      boolean NOT NULL DEFAULT false,
    ADD COLUMN retry_count        int  NOT NULL DEFAULT 0,
    ADD CONSTRAINT orders_held_chk CHECK ((held_reason IS NULL) = (held_at IS NULL));

CREATE INDEX orders_dispatch_idx ON orders (next_dispatch_at) WHERE status = 'Paid';
CREATE INDEX orders_held_idx ON orders (held_at) WHERE held_at IS NOT NULL;
CREATE INDEX orders_created_asc_idx ON orders (created_at, id);

-- Nightly three-way reconciliation: our orders against payment-service
-- (which reconciles with the bank) and provider-engine (which reconciles
-- with the suppliers). Findings are append-only evidence.
CREATE TABLE reconciliation_runs (
    id          bigserial PRIMARY KEY,
    window_from timestamptz NOT NULL,
    window_to   timestamptz NOT NULL CHECK (window_to > window_from),
    trigger     text        NOT NULL CHECK (trigger IN ('schedule', 'manual')),
    started_by  text,
    status      text        NOT NULL CHECK (status IN ('running', 'completed', 'failed')),
    checked     int         NOT NULL DEFAULT 0,
    mismatches  int         NOT NULL DEFAULT 0,
    error       text,
    started_at  timestamptz NOT NULL,
    finished_at timestamptz
);
CREATE UNIQUE INDEX reconciliation_runs_schedule_uidx ON reconciliation_runs (window_from) WHERE trigger = 'schedule';

CREATE TABLE reconciliation_mismatches (
    id                bigserial PRIMARY KEY,
    run_id            bigint      NOT NULL REFERENCES reconciliation_runs (id),
    order_id          uuid,
    payment_id        uuid,
    supplier_order_id uuid,
    kind              text        NOT NULL,
    severity          text        NOT NULL CHECK (severity IN ('critical', 'warning')),
    order_state       jsonb       NOT NULL,
    payment_state     jsonb       NOT NULL,
    supplier_state    jsonb       NOT NULL,
    created_at        timestamptz NOT NULL
);
CREATE INDEX reconciliation_mismatches_run_idx ON reconciliation_mismatches (run_id, id);
CREATE TRIGGER reconciliation_mismatches_append_only BEFORE UPDATE OR DELETE ON reconciliation_mismatches
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER reconciliation_mismatches_no_truncate BEFORE TRUNCATE ON reconciliation_mismatches
    EXECUTE FUNCTION forbid_change();
