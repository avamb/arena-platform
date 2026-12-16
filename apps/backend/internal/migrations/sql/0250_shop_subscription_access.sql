-- 0250_shop_subscription_access.sql — how a subscriber reaches "my
-- subscription" (spec 08_architecture/73 §8.2, stage S6b).
--
-- shop_subscription_codes: the 6-digit code a letter link asks for before it
-- may change money or the address. Only SHA-256 of "<subscription id>:<code>"
-- is kept, and only once the letter is sent (the letter job mints the code, so
-- it never rests in worker_jobs). A code works 15 minutes; five wrong entries
-- burn it; at most three codes an hour per subscription.
--
-- shop_subscription_logins: a sign-in letter asked for an address of one
-- organization ("my tickets" style). The request row is written at once (the
-- hourly limits count it); the one-time token is minted by the letter job and
-- works 30 minutes; spending it opens a session.
--
-- shop_subscription_sessions: a signed-in subscriber of one organization and
-- address, 4 hours, bearer token stored as SHA-256 only.
--
-- Nothing here is a permission; the rows are personal data of the buyer and
-- go with their subscription or organization (ON DELETE CASCADE). Expired
-- rows are swept by the requests themselves after a week.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE shop_subscription_codes (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id) ON DELETE CASCADE,
    code_sha256     text NULL,
    failed_attempts smallint NOT NULL DEFAULT 0 CHECK (failed_attempts BETWEEN 0 AND 5),
    created_at      timestamptz NOT NULL DEFAULT now(),
    expires_at      timestamptz NOT NULL,
    minted_at       timestamptz NULL,
    burned_at       timestamptz NULL
);
CREATE INDEX shop_subscription_codes_sub_idx ON shop_subscription_codes (subscription_id, created_at DESC);

CREATE TABLE shop_subscription_logins (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id       uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    email_norm   text NOT NULL,
    locale       text NOT NULL DEFAULT 'en',
    page_url     text NOT NULL DEFAULT '',
    ip_hash      text NOT NULL DEFAULT '',
    token_sha256 text NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NULL,
    used_at      timestamptz NULL
);
CREATE INDEX shop_subscription_logins_email_idx ON shop_subscription_logins (org_id, email_norm, created_at DESC);
CREATE INDEX shop_subscription_logins_ip_idx ON shop_subscription_logins (ip_hash, created_at DESC) WHERE ip_hash <> '';
CREATE UNIQUE INDEX shop_subscription_logins_token_uq ON shop_subscription_logins (token_sha256) WHERE token_sha256 IS NOT NULL;

CREATE TABLE shop_subscription_sessions (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id       uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    email_norm   text NOT NULL,
    token_sha256 text NOT NULL UNIQUE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    revoked_at   timestamptz NULL
);
CREATE INDEX shop_subscription_sessions_email_idx ON shop_subscription_sessions (org_id, email_norm);

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE shop_subscription_sessions;
DROP TABLE shop_subscription_logins;
DROP TABLE shop_subscription_codes;
