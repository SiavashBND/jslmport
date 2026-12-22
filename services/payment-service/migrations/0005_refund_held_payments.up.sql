-- A payment held for review (the bank captured another amount) may be
-- refunded, after two people approved it at order-service, for at most what
-- the bank captured. It keeps its review_reason as a record of why.
ALTER TABLE payment_intents DROP CONSTRAINT payment_intents_review_reason_chk;
ALTER TABLE payment_intents ADD CONSTRAINT payment_intents_review_reason_chk
    CHECK ((status = 'needs_review') = (review_reason IS NOT NULL)
           OR status IN ('succeeded', 'failed', 'refunded', 'partially_refunded'));
ALTER TABLE payment_intents ADD CONSTRAINT payment_intents_held_refund_chk
    CHECK (review_reason IS NULL OR refunded_amount <= coalesce(paid_amount, 0));
