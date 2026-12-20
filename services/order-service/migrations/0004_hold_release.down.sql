DROP INDEX IF EXISTS refund_approvals_status_idx;
DROP INDEX IF EXISTS refund_approvals_pending_uidx;
DELETE FROM refund_approvals WHERE kind <> 'refund';
CREATE UNIQUE INDEX refund_approvals_pending_uidx ON refund_approvals (order_id) WHERE status = 'pending';
ALTER TABLE refund_approvals DROP COLUMN kind;
