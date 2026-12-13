-- Fraud controls and admin accountability (ADR-0011).

-- A table whose rows can never change or disappear: UPDATE, DELETE and
-- TRUNCATE are refused for every role, the service's own included.
CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME USING ERRCODE = 'insufficient_privilege';
END $$;

-- Blocklist as an append-only log: the latest row per (kind, value) decides;
-- unblocking adds a row, it never edits or deletes one.
CREATE TABLE blocklist (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind       text NOT NULL CHECK (kind IN ('user', 'msisdn')),
    value      text NOT NULL,
    action     text NOT NULL CHECK (action IN ('block', 'unblock')),
    reason     text NOT NULL,
    actor_id   text NOT NULL,
    expires_at timestamptz,
    created_at timestamptz NOT NULL
);
CREATE INDEX blocklist_lookup_idx ON blocklist (kind, value, id DESC);
CREATE TRIGGER blocklist_append_only BEFORE UPDATE OR DELETE ON blocklist FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER blocklist_no_truncate BEFORE TRUNCATE ON blocklist EXECUTE FUNCTION forbid_change();

-- Every refused or suspicious order attempt, for the risk dashboard.
CREATE TABLE risk_events (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    rule             text NOT NULL,
    user_id          uuid,
    recipient_msisdn text,
    order_id         uuid,
    details          jsonb NOT NULL DEFAULT '{}',
    created_at       timestamptz NOT NULL
);
CREATE INDEX risk_events_created_idx ON risk_events (created_at DESC);
CREATE TRIGGER risk_events_append_only BEFORE UPDATE OR DELETE ON risk_events FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER risk_events_no_truncate BEFORE TRUNCATE ON risk_events EXECUTE FUNCTION forbid_change();

-- Admin audit log: append-only and hash-chained. Each row's hash covers its
-- content and the previous row's hash, so editing or removing a row (even by
-- someone who bypasses the triggers) breaks the chain and is detected.
CREATE TABLE admin_audit (
    id          bigint PRIMARY KEY,
    action      text NOT NULL,
    target_type text NOT NULL,
    target_id   text NOT NULL,
    actor_id    text NOT NULL,
    via         text NOT NULL,          -- the service account that called
    client_ip   text,
    request_id  text,
    reason      text NOT NULL,
    before      jsonb,
    after       jsonb,
    created_at  timestamptz NOT NULL,
    prev_hash   text NOT NULL,
    hash        text NOT NULL UNIQUE
);
CREATE INDEX admin_audit_target_idx ON admin_audit (target_type, target_id, id);
CREATE TRIGGER admin_audit_append_only BEFORE UPDATE OR DELETE ON admin_audit FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER admin_audit_no_truncate BEFORE TRUNCATE ON admin_audit EXECUTE FUNCTION forbid_change();

-- Refunds need two different admins: one requests, another approves.
CREATE TABLE refund_approvals (
    id           uuid PRIMARY KEY,
    order_id     uuid NOT NULL REFERENCES orders (id),
    requested_by text NOT NULL,
    reason       text NOT NULL,
    status       text NOT NULL CHECK (status IN ('pending', 'approved', 'rejected')),
    decided_by   text,
    decision_note text,
    created_at   timestamptz NOT NULL,
    decided_at   timestamptz,
    CHECK (decided_by IS NULL OR decided_by <> requested_by),
    CHECK ((status = 'pending') = (decided_at IS NULL))
);
-- At most one open request per order.
CREATE UNIQUE INDEX refund_approvals_pending_uidx ON refund_approvals (order_id) WHERE status = 'pending';

-- Daily caps and velocity look orders up by recipient and time.
CREATE INDEX orders_recipient_created_idx ON orders (recipient_msisdn, created_at DESC);
