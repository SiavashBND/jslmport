DROP TABLE reconciliation_mismatches;
DROP TABLE reconciliation_runs;
DROP INDEX orders_created_asc_idx;
DROP INDEX orders_held_idx;
DROP INDEX orders_dispatch_idx;
ALTER TABLE orders
    DROP CONSTRAINT orders_held_chk,
    DROP COLUMN retry_count, DROP COLUMN retry_pending,
    DROP COLUMN dispatch_error, DROP COLUMN next_dispatch_at, DROP COLUMN dispatch_attempts,
    DROP COLUMN supplier_review_at, DROP COLUMN supplier_review,
    DROP COLUMN held_at, DROP COLUMN held_reason;
