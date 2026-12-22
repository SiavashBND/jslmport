-- Mock gateway only (dev and demo): the amount the "bank" captured, when a
-- test chooses to pay a different amount than requested. NULL = as requested.
ALTER TABLE mockgw.sessions ADD COLUMN captured bigint CHECK (captured > 0);
