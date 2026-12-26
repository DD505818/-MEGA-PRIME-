-- ΩMEGA PRIME Δ — TimescaleDB rollback for migrations 001-003
-- DESTRUCTIVE: drops every candle aggregate and the raw tick table.
-- Run only against a PAPER/research database, after a backup, with the
-- ingestion writer stopped. The timescaledb extension itself is left
-- installed (dropping it would affect any other hypertable in the DB).
-- Order matters: coarser aggregates depend on candles_1m, which depends
-- on market_ticks. Policies are removed with their owning objects.

DROP MATERIALIZED VIEW IF EXISTS candles_1h;
DROP MATERIALIZED VIEW IF EXISTS candles_15m;
DROP MATERIALIZED VIEW IF EXISTS candles_5m;
DROP MATERIALIZED VIEW IF EXISTS candles_1m;
DROP TABLE IF EXISTS market_ticks;

-- Partial rollback (keep raw ticks, rebuild aggregates): run only the
-- four DROP MATERIALIZED VIEW lines above, then re-apply 002 and 003.
-- Backfill after re-apply: CALL refresh_continuous_aggregate('candles_1m', NULL, NULL);
-- then the same for candles_5m / candles_15m / candles_1h, in that order.
