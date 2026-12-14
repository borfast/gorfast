-- Token buckets for the database rate limiter. key_hash is an HMAC of the key;
-- times are Unix microseconds.
CREATE TABLE IF NOT EXISTS auth_rate_limit (
    key_hash    BYTEA PRIMARY KEY,
    tokens      DOUBLE PRECISION NOT NULL,
    burst       INTEGER NOT NULL,
    interval_us BIGINT NOT NULL,
    updated_us  BIGINT NOT NULL
);
