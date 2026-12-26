-- ΩMEGA PRIME Δ — TimescaleDB migration 003: refresh/compression/retention
-- Idempotent: every add_*_policy call passes if_not_exists => TRUE.
-- Windows are deliberately conservative for PAPER/research: raw ticks are
-- kept a full year so any candle grain can be rebuilt from source.

-- Refresh: materialize up to (but not including) the still-forming bucket;
-- the partial tail stays visible via materialized_only = false (002).
SELECT add_continuous_aggregate_policy('candles_1m',
    start_offset      => INTERVAL '3 days',
    end_offset        => INTERVAL '1 minute',
    schedule_interval => INTERVAL '1 minute',
    if_not_exists     => TRUE);

SELECT add_continuous_aggregate_policy('candles_5m',
    start_offset      => INTERVAL '7 days',
    end_offset        => INTERVAL '5 minutes',
    schedule_interval => INTERVAL '5 minutes',
    if_not_exists     => TRUE);

SELECT add_continuous_aggregate_policy('candles_15m',
    start_offset      => INTERVAL '14 days',
    end_offset        => INTERVAL '15 minutes',
    schedule_interval => INTERVAL '15 minutes',
    if_not_exists     => TRUE);

SELECT add_continuous_aggregate_policy('candles_1h',
    start_offset      => INTERVAL '30 days',
    end_offset        => INTERVAL '1 hour',
    schedule_interval => INTERVAL '1 hour',
    if_not_exists     => TRUE);

-- Compression: ticks compress after 7 days (settings in 001). Candle
-- aggregates compress after 30 days; enabling compression on a continuous
-- aggregate must precede its compression policy.
SELECT add_compression_policy('market_ticks',
    compress_after => INTERVAL '7 days',
    if_not_exists  => TRUE);

ALTER MATERIALIZED VIEW candles_1m  SET (timescaledb.compress = true);
ALTER MATERIALIZED VIEW candles_5m  SET (timescaledb.compress = true);
ALTER MATERIALIZED VIEW candles_15m SET (timescaledb.compress = true);
ALTER MATERIALIZED VIEW candles_1h  SET (timescaledb.compress = true);

SELECT add_compression_policy('candles_1m',
    compress_after => INTERVAL '30 days', if_not_exists => TRUE);
SELECT add_compression_policy('candles_5m',
    compress_after => INTERVAL '30 days', if_not_exists => TRUE);
SELECT add_compression_policy('candles_15m',
    compress_after => INTERVAL '30 days', if_not_exists => TRUE);
SELECT add_compression_policy('candles_1h',
    compress_after => INTERVAL '30 days', if_not_exists => TRUE);

-- Retention: raw ticks 365 days (rebuild window for every grain).
-- Candles are the long-lived research record: 1m 2 years, coarser grains
-- 5 years. Retention drops whole chunks only; it never deletes the
-- still-forming bucket. Shorten only with a recorded decision — dropped
-- chunks are unrecoverable without a backup restore.
SELECT add_retention_policy('market_ticks',
    drop_after => INTERVAL '365 days', if_not_exists => TRUE);
SELECT add_retention_policy('candles_1m',
    drop_after => INTERVAL '2 years', if_not_exists => TRUE);
SELECT add_retention_policy('candles_5m',
    drop_after => INTERVAL '5 years', if_not_exists => TRUE);
SELECT add_retention_policy('candles_15m',
    drop_after => INTERVAL '5 years', if_not_exists => TRUE);
SELECT add_retention_policy('candles_1h',
    drop_after => INTERVAL '5 years', if_not_exists => TRUE);
