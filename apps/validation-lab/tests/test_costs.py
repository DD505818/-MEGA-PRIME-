import numpy as np
import pandas as pd

from validation_lab import costs


def test_no_trades_no_cost():
    gross = np.full(100, 0.001)
    pos = np.zeros(100)
    r = costs.apply_costs(gross, pos, fee_bps=10, spread_bps=5)
    assert r["total_cost"] == 0.0
    assert abs(r["net_total"] - r["gross_total"]) < 1e-12


def test_turnover_cost_math():
    # one round trip: 0 -> 1 -> 0 ; cost = 2 * (10+5)bps = 30bps
    gross = np.zeros(10)
    pos = np.array([0, 1, 1, 1, 0, 0, 0, 0, 0, 0], dtype=float)
    r = costs.apply_costs(gross, pos, fee_bps=10, spread_bps=5)
    assert abs(r["total_trade_cost"] - 0.0030) < 1e-12
    assert r["n_trades"] == 2


def test_funding_accrues():
    gross = np.zeros(24)
    pos = np.ones(24)
    r = costs.apply_costs(gross, pos, fee_bps=0, spread_bps=0,
                          funding_annual_bps=365.0, periods_per_year=24 * 365)
    # 365bps/yr = 3.65%/yr; per hour 3.65%/8760; *24h = 1e-4
    assert abs(r["total_funding_cost"] - 0.0001) < 1e-12


def test_stress_monotone():
    rng = np.random.default_rng(0)
    gross = rng.normal(0.0002, 0.005, size=1000)
    pos = rng.choice([-1.0, 0.0, 1.0], size=1000)
    s = costs.cost_stress(gross, pos, fee_bps=10, spread_bps=5)
    assert s["1x"]["net_sharpe"] >= s["2x"]["net_sharpe"] >= s["3x"]["net_sharpe"]


def test_stress_fee_capped_at_published_max():
    # Ruling 2026-11-17 (Devon: "Cap it at the published max"): the
    # stressed fee never exceeds 80 bps/leg. At the adopted base fee the
    # 2x/3x stress equals the 1x run exactly.
    rng = np.random.default_rng(0)
    gross = rng.normal(0.0002, 0.005, size=1000)
    pos = rng.choice([-1.0, 0.0, 1.0], size=1000)
    s = costs.cost_stress(gross, pos, fee_bps=80, spread_bps=5)
    assert abs(s["2x"]["net_sharpe"] - s["1x"]["net_sharpe"]) < 1e-12
    assert abs(s["3x"]["net_sharpe"] - s["1x"]["net_sharpe"]) < 1e-12
    assert abs(s["2x"]["total_cost"] - s["1x"]["total_cost"]) < 1e-12
    # Below the cap the stress still bites: at a 10 bps base fee the
    # stressed fee is 20/30 bps and the stress stays monotone.
    s2 = costs.cost_stress(gross, pos, fee_bps=10, spread_bps=5)
    assert s2["1x"]["net_sharpe"] >= s2["2x"]["net_sharpe"] >= s2["3x"]["net_sharpe"]
