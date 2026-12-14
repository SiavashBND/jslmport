DROP TABLE reconciliation_mismatches;
DROP FUNCTION forbid_change();
DROP TABLE reconciliation_runs;
DROP INDEX payment_intents_created_idx;
DROP INDEX refunds_due_idx;
ALTER TABLE refunds DROP COLUMN last_error, DROP COLUMN next_attempt_at, DROP COLUMN attempts, DROP COLUMN requested_by;
