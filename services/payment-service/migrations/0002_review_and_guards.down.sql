DROP INDEX IF EXISTS payment_intents_review_idx;
DROP INDEX IF EXISTS payment_intents_gateway_reference_key;
ALTER TABLE payment_intents DROP CONSTRAINT IF EXISTS payment_intents_review_reason_chk;
ALTER TABLE payment_intents DROP COLUMN IF EXISTS paid_amount;
ALTER TABLE payment_intents DROP COLUMN IF EXISTS review_reason;
ALTER TABLE payment_intents DROP CONSTRAINT payment_intents_status_check;
ALTER TABLE payment_intents ADD CONSTRAINT payment_intents_status_check CHECK (status IN (
    'created', 'redirected', 'succeeded', 'failed', 'expired', 'refunded', 'partially_refunded'));
