DROP INDEX IF EXISTS orders_recipient_created_idx;
DROP TABLE IF EXISTS refund_approvals;
DROP TABLE IF EXISTS admin_audit;
DROP TABLE IF EXISTS risk_events;
DROP TABLE IF EXISTS blocklist;
DROP FUNCTION IF EXISTS forbid_change();
