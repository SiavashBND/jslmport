-- notification-service schema. A notification stores neither the phone
-- number nor the text: identity-service gives the number and the template
-- gives the text at send time (data minimisation).

CREATE TABLE notifications (
    id               uuid PRIMARY KEY,
    event_id         uuid NOT NULL UNIQUE,
    event_type       text NOT NULL,
    order_id         uuid NOT NULL,
    user_id          uuid,
    channel          text NOT NULL CHECK (channel IN ('sms', 'push')),
    template         text NOT NULL CHECK (template ~ '^[a-z_]{1,64}$'),
    amount           bigint CHECK (amount >= 0),
    currency         char(3) CHECK (currency IN ('IRR', 'AFN', 'USD')),
    correlation_id   text NOT NULL DEFAULT '',
    status           text NOT NULL CHECK (status IN ('pending', 'sent', 'skipped', 'failed')),
    skip_reason      text NOT NULL DEFAULT '',
    language         text NOT NULL DEFAULT '' CHECK (language IN ('', 'fa', 'prs', 'ps', 'en')),
    parts            integer NOT NULL DEFAULT 0 CHECK (parts >= 0),
    provider_ref     text NOT NULL DEFAULT '',
    attempts         integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error       text NOT NULL DEFAULT '' CHECK (char_length(last_error) <= 500),
    send_after       timestamptz NOT NULL,
    next_attempt_at  timestamptz NOT NULL,
    created_at       timestamptz NOT NULL,
    sent_at          timestamptz,
    updated_at       timestamptz NOT NULL,
    CHECK ((amount IS NULL) = (currency IS NULL)),
    CHECK (status <> 'sent' OR (sent_at IS NOT NULL AND parts > 0)),
    CHECK (status <> 'skipped' OR skip_reason <> '')
);
-- One message of each kind per order and channel, however many events say so.
CREATE UNIQUE INDEX notifications_order_template_uidx ON notifications (order_id, template, channel);
CREATE INDEX notifications_due_idx ON notifications (next_attempt_at) WHERE status = 'pending';
CREATE INDEX notifications_user_idx ON notifications (user_id, id DESC);
CREATE INDEX notifications_order_idx ON notifications (order_id, id DESC);

-- A sent SMS is history: it cannot be changed or deleted afterwards.
CREATE FUNCTION notifications_final() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'notifications are never deleted';
    END IF;
    IF OLD.status <> 'pending' THEN
        RAISE EXCEPTION 'notification % is final (%)', OLD.id, OLD.status;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER notifications_final BEFORE UPDATE OR DELETE ON notifications
    FOR EACH ROW EXECUTE FUNCTION notifications_final();

CREATE TABLE processed_events (
    event_id     uuid        PRIMARY KEY,
    event_type   text        NOT NULL,
    consumer     text        NOT NULL,
    processed_at timestamptz NOT NULL DEFAULT now()
);
