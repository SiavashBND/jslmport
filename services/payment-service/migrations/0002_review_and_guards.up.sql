-- Fraud controls (ADR-0011).
-- needs_review: the bank says the payment went through but not for the
-- locked amount (or did not confirm the amount). The payment is neither
-- succeeded nor failed until a person decides; the order is not paid,
-- not cancelled and nothing is topped up meanwhile.
ALTER TABLE payment_intents DROP CONSTRAINT payment_intents_status_check;
ALTER TABLE payment_intents ADD CONSTRAINT payment_intents_status_check CHECK (status IN (
    'created', 'redirected', 'succeeded', 'failed', 'expired', 'refunded', 'partially_refunded', 'needs_review'));
ALTER TABLE payment_intents ADD COLUMN review_reason text
    CHECK (review_reason IN ('amount_mismatch', 'amount_not_confirmed', 'reference_reused'));
-- What the bank says was paid, in the intent's currency (minor units).
ALTER TABLE payment_intents ADD COLUMN paid_amount bigint CHECK (paid_amount >= 0);
ALTER TABLE payment_intents ADD CONSTRAINT payment_intents_review_reason_chk
    CHECK ((status = 'needs_review') = (review_reason IS NOT NULL) OR status IN ('succeeded', 'failed'));
-- A bank receipt settles at most one payment: replaying the reference of a
-- paid order for another order is impossible at the database level.
CREATE UNIQUE INDEX payment_intents_gateway_reference_key
    ON payment_intents (gateway, gateway_reference) WHERE gateway_reference IS NOT NULL;
-- Payments held for review, for the dashboard and the alert.
CREATE INDEX payment_intents_review_idx ON payment_intents (updated_at) WHERE status = 'needs_review';
