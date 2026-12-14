-- Token buckets for the database rate limiter. key_hash is an HMAC of the key;
-- times are Unix microseconds.
CREATE TABLE IF NOT EXISTS auth_rate_limit (
    key_hash    BLOB NOT NULL PRIMARY KEY CHECK (typeof(key_hash) = 'blob'),
    tokens      REAL NOT NULL,
    burst       INTEGER NOT NULL,
    interval_us INTEGER NOT NULL,
    updated_us  INTEGER NOT NULL
);
