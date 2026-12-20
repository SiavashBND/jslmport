-- M1.9: a held order is released only by two people (one requests, a
-- different one approves), like an admin refund. Same table, new kind.
ALTER TABLE refund_approvals ADD COLUMN kind text NOT NULL DEFAULT 'refund'
    CHECK (kind IN ('refund', 'release_hold'));
DROP INDEX refund_approvals_pending_uidx;
-- At most one open request per order and kind.
CREATE UNIQUE INDEX refund_approvals_pending_uidx ON refund_approvals (order_id, kind) WHERE status = 'pending';
CREATE INDEX refund_approvals_status_idx ON refund_approvals (status, created_at DESC, id DESC);
