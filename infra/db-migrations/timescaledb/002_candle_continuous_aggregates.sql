-- ΩMEGA PRIME Δ — TimescaleDB migration 002: candle continuous aggregates
-- 1m derives from market_ticks (001); 5m/15m/1h derive hierarchically
-- from candles_1m (TimescaleDB 2.x hierarchical continuous aggregates),
-- so every grain is consistent with the 1m grain by construction.
-- Idempotent: CREATE MATERIALIZED VIEW IF NOT EXISTS. Note: re-running
-- after editing a view definition does NOT update the existing view;
-- change definitions via rollback.sql + re-apply, never in place.
-- materialized_only = false: reads merge the not-yet-materialized tail,
-- so the current (partial) candle is visible without waiting for refresh.

CREATE MATERIALIZED VIEW IF NOT EXISTS candles_1m
WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT
    time_bucket(INTERVAL '1 minute', time) AS bucket,
    venue,
    symbol,
    first(price, time) AS open,
    max(price)         AS high,
    min(price)         AS low,
    last(price, time)  AS close,
    sum(quantity)      AS volume,
    count(*)           AS trades
FROM market_ticks
GROUP BY bucket, venue, symbol
WITH NO DATA;

CREATE MATERIALIZED VIEW IF NOT EXISTS candles_5m
WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT
    time_bucket(INTERVAL '5 minutes', bucket) AS bucket,
    venue,
    symbol,
    first(open, bucket)  AS open,
    max(high)            AS high,
    min(low)             AS low,
    last(close, bucket)  AS close,
    sum(volume)          AS volume,
    sum(trades)          AS trades
FROM candles_1m
GROUP BY 1, venue, symbol
WITH NO DATA;

CREATE MATERIALIZED VIEW IF NOT EXISTS candles_15m
WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT
    time_bucket(INTERVAL '15 minutes', bucket) AS bucket,
    venue,
    symbol,
    first(open, bucket)  AS open,
    max(high)            AS high,
    min(low)             AS low,
    last(close, bucket)  AS close,
    sum(volume)          AS volume,
    sum(trades)          AS trades
FROM candles_1m
GROUP BY 1, venue, symbol
WITH NO DATA;

CREATE MATERIALIZED VIEW IF NOT EXISTS candles_1h
WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT
    time_bucket(INTERVAL '1 hour', bucket) AS bucket,
    venue,
    symbol,
    first(open, bucket)  AS open,
    max(high)            AS high,
    min(low)             AS low,
    last(close, bucket)  AS close,
    sum(volume)          AS volume,
    sum(trades)          AS trades
FROM candles_1m
GROUP BY 1, venue, symbol
WITH NO DATA;

-- Lookup indexes for the dominant query shape (one stream, time range).
CREATE INDEX IF NOT EXISTS idx_candles_1m_stream  ON candles_1m  (venue, symbol, bucket DESC);
CREATE INDEX IF NOT EXISTS idx_candles_5m_stream  ON candles_5m  (venue, symbol, bucket DESC);
CREATE INDEX IF NOT EXISTS idx_candles_15m_stream ON candles_15m (venue, symbol, bucket DESC);
CREATE INDEX IF NOT EXISTS idx_candles_1h_stream  ON candles_1h  (venue, symbol, bucket DESC);
