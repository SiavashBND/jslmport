-- M1.9: manual changes to exchange rates and pricing rules take two
-- different admins (security directive 8). A request keeps its full inputs,
-- the computed result and the decision; decided requests cannot change.
CREATE TABLE change_requests (
    id            uuid PRIMARY KEY,
    kind          text NOT NULL CHECK (kind IN ('fx_rate', 'pricing_rule')),
    payload       jsonb NOT NULL,
    result        jsonb NOT NULL,
    flagged       boolean NOT NULL DEFAULT false,
    requested_by  text NOT NULL CHECK (requested_by <> ''),
    reason        text NOT NULL CHECK (char_length(reason) BETWEEN 3 AND 500),
    status        text NOT NULL CHECK (status IN ('pending', 'approved', 'rejected')),
    decided_by    text,
    decision_note text,
    decided_at    timestamptz,
    applied_id    uuid,
    created_at    timestamptz NOT NULL,
    CHECK (decided_by IS NULL OR lower(btrim(decided_by)) <> lower(btrim(requested_by))),
    CHECK ((status = 'pending') = (decided_at IS NULL)),
    CHECK ((status = 'approved') = (applied_id IS NOT NULL))
);
-- One open manual rate at a time.
CREATE UNIQUE INDEX change_requests_one_fx_pending ON change_requests (kind) WHERE status = 'pending' AND kind = 'fx_rate';
CREATE INDEX change_requests_list_idx ON change_requests (status, id DESC);

CREATE FUNCTION change_requests_final() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' OR TG_OP = 'TRUNCATE' THEN
        RAISE EXCEPTION 'change_requests are never deleted';
    END IF;
    IF OLD.status <> 'pending' THEN
        RAISE EXCEPTION 'a decided change request cannot change';
    END IF;
    IF NEW.id <> OLD.id OR NEW.kind <> OLD.kind OR NEW.payload <> OLD.payload OR NEW.result <> OLD.result
        OR NEW.requested_by <> OLD.requested_by OR NEW.reason <> OLD.reason OR NEW.created_at <> OLD.created_at THEN
        RAISE EXCEPTION 'only the decision of a change request can be recorded';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER change_requests_final BEFORE UPDATE OR DELETE ON change_requests FOR EACH ROW EXECUTE FUNCTION change_requests_final();
CREATE TRIGGER change_requests_no_truncate BEFORE TRUNCATE ON change_requests EXECUTE FUNCTION change_requests_final();

-- Recorded rates are history: quotes point at them. Never changed or deleted.
CREATE FUNCTION fx_rates_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'fx_rates are append-only';
END $$;
CREATE TRIGGER fx_rates_append_only BEFORE UPDATE OR DELETE ON fx_rates FOR EACH ROW EXECUTE FUNCTION fx_rates_append_only();
CREATE TRIGGER fx_rates_no_truncate BEFORE TRUNCATE ON fx_rates EXECUTE FUNCTION fx_rates_append_only();
