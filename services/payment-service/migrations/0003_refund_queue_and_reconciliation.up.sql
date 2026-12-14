-- M1.7: refunds requested by order-service are queued, then sent by a
-- worker (never inside the consumer's transaction); nightly reconciliation
-- of our payments against the bank (gateway inquiry).

ALTER TABLE refunds
    ADD COLUMN requested_by    text        NOT NULL DEFAULT 'admin_api'
        CHECK (requested_by IN ('admin_api', 'order_event')),
    ADD COLUMN attempts        int         NOT NULL DEFAULT 0,
    ADD COLUMN next_attempt_at timestamptz,
    ADD COLUMN last_error      text;
CREATE INDEX refunds_due_idx ON refunds (next_attempt_at) WHERE status = 'pending';

CREATE INDEX payment_intents_created_idx ON payment_intents (created_at, id);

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
-- One scheduled run per night.
CREATE UNIQUE INDEX reconciliation_runs_schedule_uidx ON reconciliation_runs (window_from) WHERE trigger = 'schedule';

CREATE TABLE reconciliation_mismatches (
    id         bigserial PRIMARY KEY,
    run_id     bigint      NOT NULL REFERENCES reconciliation_runs (id),
    payment_id uuid,
    order_id   uuid,
    kind       text        NOT NULL,
    ours       jsonb       NOT NULL,
    bank       jsonb       NOT NULL,
    details    jsonb       NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL
);
CREATE INDEX reconciliation_mismatches_run_idx ON reconciliation_mismatches (run_id, id);

-- Findings are evidence: append-only.
CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END $$;
CREATE TRIGGER reconciliation_mismatches_append_only
    BEFORE UPDATE OR DELETE ON reconciliation_mismatches
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER reconciliation_mismatches_no_truncate
    BEFORE TRUNCATE ON reconciliation_mismatches
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
