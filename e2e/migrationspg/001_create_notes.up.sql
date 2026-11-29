CREATE TABLE notes (
    id         BIGSERIAL PRIMARY KEY,
    title      TEXT      NOT NULL,
    body       TEXT,
    created_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE audit_log (
    id         BIGSERIAL PRIMARY KEY,
    action     TEXT      NOT NULL,
    note_id    BIGINT    NOT NULL,
    created_at TIMESTAMPTZ NOT NULL
);
