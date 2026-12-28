-- Accounts blocked across the platform. An account is what the identity
-- provider vouches for (issuer, connector, subject), never an email, which
-- can change hands.
CREATE TABLE account_blocks (
    id         uuid PRIMARY KEY,
    issuer     TEXT NOT NULL,
    connector  TEXT NOT NULL DEFAULT '',
    subject    TEXT NOT NULL,
    email      TEXT NOT NULL DEFAULT '', -- as last seen, to recognise the account
    reason     TEXT NOT NULL DEFAULT '',
    blocked_by TEXT NOT NULL DEFAULT '',
    service    BOOLEAN NOT NULL DEFAULT false, -- made by a service of the platform, not by a person
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (issuer, connector, subject)
);
