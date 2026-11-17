"""After-cost accounting. Every number downstream is net of costs, or it is fiction.

Cost model (per bar):
  turnover      = |position[t] - position[t-1]|   (position in {-1, 0, 1})
  trade_cost    = turnover * (fee_bps + spread_slippage_bps) / 1e4
  funding_cost  = |position[t]| * funding_annual_bps / 1e4 / periods_per_year
  net_return[t] = gross_return[t] - trade_cost - funding_cost

cost_stress re-runs at 1x / 2x / 3x cost multiples, with the stressed fee
capped at the highest published Kraken Pro taker rate (80 bps/leg, Tier 1)
per Devon's ruling 2026-11-17 ("Cap it at the published max"): a stress test
must not charge a fee Kraken does not publish. The spread stays at base, so
at the 80 bps base fee the 2x/3x stress equals the 1x run exactly and the
stress gates stay in place but can no longer fail a candidate that passes 1x.
Funding stress is unchanged (still multiplied) — the ruling caps the fee only.
"""

import numpy as np
import pandas as pd

from .metrics import sharpe, total_return

# Version of the after-cost accounting model. Bumped only when the formulas
# above change; persisted in every report's lineage block.
# 1.1.0 (2026-11-17): cost_stress caps the stressed fee at the published
# Kraken Pro maximum (80 bps/leg) per Devon's ruling. apply_costs unchanged.
COST_MODEL_VERSION = "1.1.0"


def apply_costs(gross_returns, positions, fee_bps, spread_bps,
                funding_annual_bps=0.0, periods_per_year=24 * 365,
                cost_multiplier=1.0):
    gross = pd.Series(np.asarray(gross_returns, dtype=float)).reset_index(drop=True)
    pos = pd.Series(np.asarray(positions, dtype=float)).reset_index(drop=True)
    if len(gross) != len(pos):
        raise ValueError("gross_returns and positions must have equal length")
    pos = pos.fillna(0.0).clip(-1, 1)
    turnover = pos.diff().abs().fillna(pos.abs())
    trade_cost = turnover * (fee_bps + spread_bps) / 1e4 * cost_multiplier
    funding_cost = pos.abs() * funding_annual_bps / 1e4 / periods_per_year * cost_multiplier
    net = gross - trade_cost - funding_cost
    return {
        "net_returns": net,
        "gross_total": float(total_return(gross)),
        "net_total": float(total_return(net)),
        "total_trade_cost": float(trade_cost.sum()),
        "total_funding_cost": float(funding_cost.sum()),
        "total_cost": float(trade_cost.sum() + funding_cost.sum()),
        "n_trades": int((turnover > 0).sum()),
        "net_sharpe": sharpe(net, periods_per_year),
        "gross_sharpe": sharpe(gross, periods_per_year),
        "cost_multiplier": cost_multiplier,
    }


def cost_stress(gross_returns, positions, fee_bps, spread_bps,
                funding_annual_bps=0.0, periods_per_year=24 * 365,
                multipliers=(1.0, 2.0, 3.0),
                published_max_fee_bps=80.0):
    """Stress the cost model at 1x/2x/3x, with the stressed fee capped at
    the highest published Kraken Pro taker rate (published_max_fee_bps).

    Ruling 2026-11-17 (Devon: "Cap it at the published max"): 2x of the
    80 bps base fee is 160 bps/leg and 3x is 240 bps/leg — rates Kraken
    does not publish for Pro (Tier 1 taker 0.80% is the published max;
    fees fall with volume). The spread stays at its base value and the
    funding multiple is unchanged, so at the 80 bps base fee the 2x/3x
    runs equal the 1x run exactly.
    """
    out = {}
    for m in multipliers:
        eff_fee = min(fee_bps * m, published_max_fee_bps)
        r = apply_costs(gross_returns, positions, eff_fee, spread_bps,
                        funding_annual_bps * m, periods_per_year, 1.0)
        out[f"{m:g}x"] = {
            "net_total_return": r["net_total"],
            "net_sharpe": r["net_sharpe"],
            "total_cost": r["total_cost"],
            "n_trades": r["n_trades"],
        }
    return out
