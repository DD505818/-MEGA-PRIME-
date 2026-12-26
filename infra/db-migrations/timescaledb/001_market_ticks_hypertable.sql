-- ΩMEGA PRIME Δ — TimescaleDB migration 001: market tick hypertable
-- PAPER/research data layer only. No order, account, or credential data.
-- Idempotent: safe to re-run (IF NOT EXISTS throughout).
-- Requires: PostgreSQL 14+ with TimescaleDB 2.x available to CREATE EXTENSION.
-- Apply order: 001 -> 002 -> 003. Rollback: see rollback.sql (destructive).

CREATE EXTENSION IF NOT EXISTS timescaledb;

-- Finest-grain ingested trades. Candle aggregates (002) derive from this
-- table, so no candle grain is ever stored twice as a source of truth.
CREATE TABLE IF NOT EXISTS market_ticks (
    time     TIMESTAMPTZ   NOT NULL,
    venue    TEXT          NOT NULL,
    symbol   TEXT          NOT NULL,
    price    NUMERIC(20,8) NOT NULL CHECK (price > 0),
    quantity NUMERIC(20,8) NOT NULL CHECK (quantity >= 0),
    trade_id TEXT,
    side     TEXT          CHECK (side IN ('buy', 'sell'))
);

-- Natural dedup key when the venue supplies a trade id; rows without one
-- are accepted as-is (NULLs never conflict in a unique index). A unique
-- index, not a PRIMARY KEY: PK columns are implicitly NOT NULL, which
-- would reject id-less ticks. Includes the partition column (time), as
-- TimescaleDB requires of unique indexes on a hypertable.
CREATE UNIQUE INDEX IF NOT EXISTS uq_market_ticks_trade
    ON market_ticks (venue, symbol, time, trade_id);

-- 1-day chunks: ~1 chunk/day/venue-symbol stream keeps compression and
-- retention jobs granular without excessive chunk count at PAPER scale.
SELECT create_hypertable(
    'market_ticks', 'time',
    chunk_time_interval => INTERVAL '1 day',
    if_not_exists       => TRUE
);

CREATE INDEX IF NOT EXISTS idx_market_ticks_symbol_time
    ON market_ticks (symbol, time DESC);
CREATE INDEX IF NOT EXISTS idx_market_ticks_venue_symbol_time
    ON market_ticks (venue, symbol, time DESC);

-- Columnar compression, segmented by stream so per-symbol scans stay
-- selective after compression. Policy (when) is in 003.
ALTER TABLE market_ticks SET (
    timescaledb.compress,
    timescaledb.compress_segmentby = 'venue,symbol',
    timescaledb.compress_orderby   = 'time DESC'
);
