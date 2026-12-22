ALTER TABLE payment_intents DROP CONSTRAINT payment_intents_held_refund_chk;
ALTER TABLE payment_intents DROP CONSTRAINT payment_intents_review_reason_chk;
ALTER TABLE payment_intents ADD CONSTRAINT payment_intents_review_reason_chk
    CHECK ((status = 'needs_review') = (review_reason IS NOT NULL) OR status IN ('succeeded', 'failed'));
