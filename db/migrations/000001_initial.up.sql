CREATE TABLE IF NOT EXISTS listings (
    id          BIGSERIAL PRIMARY KEY,
    source      VARCHAR(20)   NOT NULL,
    external_id VARCHAR(100)  NOT NULL,
    url         TEXT          NOT NULL,
    title       TEXT,
    price       BIGINT,
    rooms       INT,
    area        DECIMAL(8, 2),
    floor       INT,
    total_floors INT,
    address     TEXT,
    metro       TEXT,
    image_url   TEXT,
    published_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ   NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_listings_source_id UNIQUE (source, external_id)
);

CREATE INDEX idx_listings_created ON listings (created_at DESC);
CREATE INDEX idx_listings_source   ON listings (source, created_at DESC);