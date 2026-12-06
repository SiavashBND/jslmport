-- identity: users, RBAC, devices, sessions, refresh tokens, outbox.
CREATE TABLE users (
    id           uuid        PRIMARY KEY,
    phone_e164   text        NOT NULL UNIQUE CHECK (phone_e164 ~ '^\+[1-9][0-9]{7,14}$'),
    status       text        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'blocked')),
    country_code char(2)     NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE roles (
    id          smallserial PRIMARY KEY,
    code        text NOT NULL UNIQUE,
    description text NOT NULL DEFAULT ''
);

CREATE TABLE permissions (
    id          smallserial PRIMARY KEY,
    code        text NOT NULL UNIQUE,
    description text NOT NULL DEFAULT ''
);

CREATE TABLE role_permissions (
    role_id       smallint NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    permission_id smallint NOT NULL REFERENCES permissions (id) ON DELETE CASCADE,
    PRIMARY KEY (role_id, permission_id)
);

CREATE TABLE user_roles (
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role_id    smallint    NOT NULL REFERENCES roles (id),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, role_id)
);

CREATE TABLE devices (
    id           uuid        PRIMARY KEY,
    user_id      uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    device_id    text        NOT NULL,
    name         text        NOT NULL DEFAULT '',
    platform     text        NOT NULL CHECK (platform IN ('android', 'ios', 'web')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, device_id)
);

CREATE TABLE sessions (
    id                 uuid        PRIMARY KEY,
    user_id            uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    device_id          uuid        NOT NULL REFERENCES devices (id) ON DELETE CASCADE,
    refresh_token_hash text        NOT NULL UNIQUE, -- current token of the rotation chain
    expires_at         timestamptz NOT NULL,
    revoked_at         timestamptz,
    revoke_reason      text,
    created_at         timestamptz NOT NULL DEFAULT now(),
    last_refreshed_at  timestamptz
);
CREATE INDEX sessions_user_idx ON sessions (user_id) WHERE revoked_at IS NULL;

-- Every refresh token ever issued (only hashes). Presenting a used one
-- reveals token theft and revokes the session.
CREATE TABLE refresh_tokens (
    token_hash text        PRIMARY KEY,
    session_id uuid        NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    issued_at  timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    used_at    timestamptz
);
CREATE INDEX refresh_tokens_session_idx ON refresh_tokens (session_id);

-- Profile module: own schema, no foreign keys into the identity tables so it
-- can be split into its own service later (ADR-0002).
CREATE SCHEMA profile;

CREATE TABLE profile.profiles (
    user_id            uuid        PRIMARY KEY,
    full_name          text        NOT NULL DEFAULT '',
    language           text        NOT NULL DEFAULT 'fa' CHECK (language IN ('fa', 'prs', 'en')),
    notification_prefs jsonb       NOT NULL DEFAULT '{"sms": true, "push": true}',
    updated_at         timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE profile.addresses (
    id           uuid        PRIMARY KEY,
    user_id      uuid        NOT NULL,
    label        text        NOT NULL DEFAULT '',
    country_code char(2)     NOT NULL CHECK (country_code IN ('IR', 'AF')),
    province     text        NOT NULL DEFAULT '',
    city         text        NOT NULL,
    line1        text        NOT NULL,
    postal_code  text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX addresses_user_idx ON profile.addresses (user_id, created_at);

-- Transactional outbox (shared/go/outbox.Schema).
CREATE TABLE outbox (
    id           uuid        PRIMARY KEY,
    aggregate_id text        NOT NULL,
    event_type   text        NOT NULL,
    routing_key  text        NOT NULL,
    payload      jsonb       NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz,
    attempts     int         NOT NULL DEFAULT 0,
    last_error   text
);
CREATE INDEX outbox_unpublished_idx ON outbox (created_at) WHERE published_at IS NULL;
