-- Shared schema, row-level tenancy: every row says whose it is (see tenants.go).
CREATE TABLE tenant_notes (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id TEXT NOT NULL,
    title     TEXT NOT NULL
);
CREATE INDEX tenant_notes_tenant ON tenant_notes (tenant_id);
