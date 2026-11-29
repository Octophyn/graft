CREATE TABLE notes (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    title      TEXT      NOT NULL,
    body       TEXT,
    created_at TIMESTAMP NOT NULL
);

CREATE TABLE audit_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    action     TEXT      NOT NULL,
    note_id    INTEGER   NOT NULL,
    created_at TIMESTAMP NOT NULL
);
