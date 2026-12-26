# TimescaleDB market-data migrations

PAPER/research candle store. Complements `../init.sql` (audit/signals/
orders); nothing here touches order or account state, and no migration in
this directory is run by any deploy path automatically.

| File | Contents |
| --- | --- |
| `001_market_ticks_hypertable.sql` | `timescaledb` extension, `market_ticks` hypertable (1-day chunks), stream indexes, compression settings |
| `002_candle_continuous_aggregates.sql` | `candles_1m` from ticks; `candles_5m` / `candles_15m` / `candles_1h` hierarchically from `candles_1m`; real-time tail (`materialized_only = false`) |
| `003_refresh_compression_retention_policies.sql` | Refresh policies per grain, compression (ticks 7d, candles 30d), retention (ticks 365d, 1m 2y, coarser 5y) |
| `rollback.sql` | Destructive teardown + partial-rollback/backfill notes |

## Apply (manual, PAPER/research database only)

```bash
psql "$POSTGRES_DSN" -v ON_ERROR_STOP=1 -f 001_market_ticks_hypertable.sql
psql "$POSTGRES_DSN" -v ON_ERROR_STOP=1 -f 002_candle_continuous_aggregates.sql
psql "$POSTGRES_DSN" -v ON_ERROR_STOP=1 -f 003_refresh_compression_retention_policies.sql
```

All three are idempotent (`IF NOT EXISTS` / `if_not_exists => TRUE`), so
re-running the sequence is a no-op. Caveat: editing a continuous-aggregate
definition and re-running `002` does **not** alter the existing view —
use the partial rollback in `rollback.sql`, then re-apply and backfill.

First backfill after loading historical ticks (views are created
`WITH NO DATA`):

```sql
CALL refresh_continuous_aggregate('candles_1m', NULL, NULL);
CALL refresh_continuous_aggregate('candles_5m', NULL, NULL);
CALL refresh_continuous_aggregate('candles_15m', NULL, NULL);
CALL refresh_continuous_aggregate('candles_1h', NULL, NULL);
```

Requires PostgreSQL 14+ and TimescaleDB 2.x (hierarchical continuous
aggregates, `if_not_exists` policy arguments).
