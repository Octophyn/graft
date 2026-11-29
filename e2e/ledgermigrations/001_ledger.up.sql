-- Database per tenant: this runs in each tenant's own database when it is first used.
CREATE TABLE ledger (
    id     INTEGER PRIMARY KEY AUTOINCREMENT,
    memo   TEXT    NOT NULL,
    amount INTEGER NOT NULL
);
