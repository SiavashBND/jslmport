DROP SCHEMA IF EXISTS mockgw CASCADE;
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS processed_events;
DROP TABLE IF EXISTS outbox;
DROP TABLE IF EXISTS refunds;
DROP TABLE IF EXISTS gateway_callbacks;
DROP TABLE IF EXISTS payment_attempts;
DROP TABLE IF EXISTS payment_intents;
