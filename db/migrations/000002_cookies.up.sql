CREATE TABLE IF NOT EXISTS cookies (
    id             BIGSERIAL    PRIMARY KEY,
    provider       VARCHAR(20)  NOT NULL,
    external_id    VARCHAR(100) NOT NULL DEFAULT '',
    cookies        JSONB        NOT NULL DEFAULT '{}',
    status_history INT[]        DEFAULT '{}',
    purchased_at   TIMESTAMPTZ,
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_cookies_provider UNIQUE (provider)
);
