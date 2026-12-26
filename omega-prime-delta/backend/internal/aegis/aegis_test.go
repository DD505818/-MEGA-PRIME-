package aegis

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
)

func bp(b bool) *bool       { return &b }
func fp(f float64) *float64 { return &f }
func sp(s string) *string   { return &s }

// baseline mirrors verifier/v3/aegis-22.test.ts baseline(): all 22 PASS, PAPER.
func baseline() Snapshot {
	return Snapshot{
		Version:            1,
		ConfigVersion:      "risk-v1",
		ObservedAtMs:       1_700_000_000_000,
		MarketSnapshotHash: "sha256:" + strings.Repeat("a", 64),
		RiskSnapshotHash:   "sha256:" + strings.Repeat("b", 64),
		Environment:        EnvPaper,
		KillSwitchActive:   bp(false),
		Market: Market{
			AgeMs: fp(100), FutureDated: bp(false), SequenceIntegrity: bp(true),
			SessionAllowed: bp(true), SpreadBps: fp(2),
			LiquidityAvailableNotional: fp(100_000), ExpectedSlippageBps: fp(3),
			VolatilityPermitted: bp(true), MacroRiskPermitted: bp(true),
		},
		Broker:   Broker{Healthy: bp(true)},
		Audit:    Audit{Available: bp(true)},
		Strategy: Strategy{Health: sp("active"), Confidence: fp(0.82), EvidenceValid: bp(true)},
		Trade: Trade{
			Side: sp("BUY"), EntryPrice: fp(100), StopPrice: fp(99),
			StopTightenOnly: bp(true), GrossEdgeBps: fp(20), FeeBps: fp(5),
		},
		Portfolio: Portfolio{
			Equity: fp(10_000), DailyLossPct: fp(0.005), DrawdownPct: fp(0.02),
			VarPct: fp(0.02), CvarPct: fp(0.03), ConcentrationPct: fp(0.05),
			Correlation: fp(0.20), TotalOpenRiskPct: fp(0.01),
			GrossOpenNotional: fp(0), PendingOrderNotional: fp(0),
		},
	}
}

func gateByID(t *testing.T, d Decision, id string) GateResult {
	t.Helper()
	for _, g := range d.Gates {
		if g.ID == id {
			return g
		}
	}
	t.Fatalf("missing gate %s in %+v", id, d.Gates)
	return GateResult{}
}

func mustEval(t *testing.T, s Snapshot) Decision {
	t.Helper()
	d, err := EvaluateDefault(s)
	if err != nil {
		t.Fatalf("EvaluateDefault error: %v", err)
	}
	return d
}

func assertRejected(t *testing.T, d Decision) {
	t.Helper()
	if d.Status != StatusReject || d.ExecutionAllowed || d.ApprovedQuantity != 0 || d.ApprovedNotional != 0 {
		t.Fatalf("expected fail-closed REJECT, got %+v", d)
	}
}

func TestBaselineAllPassPaperAllow(t *testing.T) {
	d := mustEval(t, baseline())
	if len(d.Gates) != 22 {
		t.Fatalf("gates = %d, want 22", len(d.Gates))
	}
	for i, g := range d.Gates {
		want := fmt.Sprintf("G%02d", i+1)
		if g.ID != want || g.Status != GatePass {
			t.Fatalf("gate %d = %+v, want %s PASS", i, g, want)
		}
	}
	if d.Status != StatusAllow || !d.ExecutionAllowed {
		t.Fatalf("status=%s execution=%v, want ALLOW/true", d.Status, d.ExecutionAllowed)
	}
	// risk budget 10000*0.0025=25 over stop distance 1 => qty 25, notional 2500.
	if d.ApprovedQuantity != 25 || d.ApprovedNotional != 2500 {
		t.Fatalf("qty=%v notional=%v, want 25/2500", d.ApprovedQuantity, d.ApprovedNotional)
	}
	if d.ProposedRiskPct > DefaultConfig().MaxRiskPerTradePct+1e-12 {
		t.Fatalf("proposed risk %v exceeds cap", d.ProposedRiskPct)
	}
	if d.MarketSnapshotHash != baseline().MarketSnapshotHash || d.RiskSnapshotHash != baseline().RiskSnapshotHash {
		t.Fatalf("hashes not echoed: %+v", d)
	}
}

func TestDefaultConfigCanonicalPaperCaps(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.MaxRiskPerTradePct != 0.0025 || cfg.MaxDailyLossPct != 0.015 ||
		cfg.MaxDrawdownPct != 0.04 || cfg.MaxLeverage != 1 {
		t.Fatalf("non-canonical PAPER caps: %+v", cfg)
	}
	for _, env := range cfg.AllowedEnvironments {
		if env == EnvLiveSafe || env == EnvLiveFull {
			t.Fatalf("LIVE env in defaults: %v", env)
		}
	}
}

func TestObserveOnlyEnvironments(t *testing.T) {
	for _, env := range []Environment{EnvBacktest, EnvShadow} {
		s := baseline()
		s.Environment = env
		d := mustEval(t, s)
		if d.Status != StatusObserve || d.ExecutionAllowed || d.ApprovedQuantity <= 0 {
			t.Fatalf("%s: %+v, want OBSERVE, no execution, qty>0", env, d)
		}
	}
}

func TestLiveAlwaysBlockedEvenIfConfigAllows(t *testing.T) {
	for _, env := range []Environment{EnvLiveSafe, EnvLiveFull} {
		for _, allowLive := range []bool{false, true} {
			s := baseline()
			s.Environment = env
			cfg := DefaultConfig()
			if allowLive {
				cfg.AllowedEnvironments = append(cfg.AllowedEnvironments, env)
			}
			d, err := Evaluate(s, cfg)
			if err != nil {
				t.Fatalf("%s allowLive=%v: %v", env, allowLive, err)
			}
			if g := gateByID(t, d, "G01"); g.Status != GateBlock {
				t.Fatalf("%s allowLive=%v: G01=%s, want BLOCK", env, allowLive, g.Status)
			}
			assertRejected(t, d)
		}
	}
	// Unknown environment strings also fail closed at G01.
	s := baseline()
	s.Environment = Environment("LIVE")
	d := mustEval(t, s)
	if g := gateByID(t, d, "G01"); g.Status != GateBlock {
		t.Fatalf("unknown env G01=%s, want BLOCK", g.Status)
	}
	assertRejected(t, d)
}

// Every gate has an independently testable fail-closed BLOCK/UNKNOWN path.
func TestEachGateFailClosed(t *testing.T) {
	cases := []struct {
		id     string
		mutate func(*Snapshot)
		want   GateStatus
	}{
		{"G01", func(s *Snapshot) { s.Environment = EnvLiveFull }, GateBlock},
		{"G02", func(s *Snapshot) { s.KillSwitchActive = bp(true) }, GateBlock},
		{"G03", func(s *Snapshot) { s.Market.AgeMs = fp(1001) }, GateBlock},
		{"G04", func(s *Snapshot) { s.Market.SequenceIntegrity = bp(false) }, GateBlock},
		{"G05", func(s *Snapshot) { s.Market.SessionAllowed = bp(false) }, GateBlock},
		{"G06", func(s *Snapshot) { s.Broker.Healthy = bp(false) }, GateBlock},
		{"G07", func(s *Snapshot) { s.Audit.Available = bp(false) }, GateBlock},
		{"G08", func(s *Snapshot) { s.Market.SpreadBps = fp(26) }, GateBlock},
		{"G09", func(s *Snapshot) { s.Market.LiquidityAvailableNotional = fp(100) }, GateBlock},
		{"G10", func(s *Snapshot) { s.Market.ExpectedSlippageBps = fp(31) }, GateBlock},
		{"G11", func(s *Snapshot) { s.Market.VolatilityPermitted = bp(false) }, GateBlock},
		{"G12", func(s *Snapshot) { s.Market.MacroRiskPermitted = bp(false) }, GateBlock},
		{"G13", func(s *Snapshot) { s.Strategy.Health = sp("quarantined") }, GateBlock},
		{"G14", func(s *Snapshot) { s.Strategy.Confidence = fp(0.5) }, GateBlock},
		{"G15", func(s *Snapshot) { s.Trade.GrossEdgeBps = fp(10) }, GateBlock},
		{"G16", func(s *Snapshot) { s.Trade.StopPrice = fp(101) }, GateBlock},
		{"G17", func(s *Snapshot) { s.Portfolio.Equity = nil }, GateUnknown},
		{"G18", func(s *Snapshot) { s.Trade.EntryPrice = nil }, GateUnknown},
		{"G19", func(s *Snapshot) { s.Portfolio.DailyLossPct = fp(0.02) }, GateBlock},
		{"G20", func(s *Snapshot) { s.Portfolio.DrawdownPct = fp(0.08) }, GateBlock},
		{"G21", func(s *Snapshot) { s.Portfolio.ConcentrationPct = fp(0.11) }, GateBlock},
		{"G22", func(s *Snapshot) { s.Portfolio.Correlation = fp(0.80) }, GateBlock},
	}
	if len(cases) != 22 {
		t.Fatalf("cases = %d, want 22", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			s := baseline()
			tc.mutate(&s)
			d := mustEval(t, s)
			if g := gateByID(t, d, tc.id); g.Status != tc.want {
				t.Fatalf("%s status=%s (%s), want %s", tc.id, g.Status, g.Reason, tc.want)
			}
			assertRejected(t, d)
		})
	}
}

// Nil (UNKNOWN) authority at every nullable input blocks execution.
func TestNilAuthorityBlocks(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Snapshot)
		gate   string
	}{
		{"kill_switch", func(s *Snapshot) { s.KillSwitchActive = nil }, "G02"},
		{"age", func(s *Snapshot) { s.Market.AgeMs = nil }, "G03"},
		{"future_dated", func(s *Snapshot) { s.Market.FutureDated = nil }, "G03"},
		{"sequence", func(s *Snapshot) { s.Market.SequenceIntegrity = nil }, "G04"},
		{"session", func(s *Snapshot) { s.Market.SessionAllowed = nil }, "G05"},
		{"broker", func(s *Snapshot) { s.Broker.Healthy = nil }, "G06"},
		{"audit", func(s *Snapshot) { s.Audit.Available = nil }, "G07"},
		{"spread", func(s *Snapshot) { s.Market.SpreadBps = nil }, "G08"},
		{"liquidity", func(s *Snapshot) { s.Market.LiquidityAvailableNotional = nil }, "G09"},
		{"slippage", func(s *Snapshot) { s.Market.ExpectedSlippageBps = nil }, "G10"},
		{"volatility", func(s *Snapshot) { s.Market.VolatilityPermitted = nil }, "G11"},
		{"macro", func(s *Snapshot) { s.Market.MacroRiskPermitted = nil }, "G12"},
		{"health", func(s *Snapshot) { s.Strategy.Health = nil }, "G13"},
		{"confidence", func(s *Snapshot) { s.Strategy.Confidence = nil }, "G14"},
		{"evidence", func(s *Snapshot) { s.Strategy.EvidenceValid = nil }, "G14"},
		{"gross_edge", func(s *Snapshot) { s.Trade.GrossEdgeBps = nil }, "G15"},
		{"fee", func(s *Snapshot) { s.Trade.FeeBps = nil }, "G15"},
		{"side", func(s *Snapshot) { s.Trade.Side = nil }, "G16"},
		{"stop_tighten", func(s *Snapshot) { s.Trade.StopTightenOnly = nil }, "G16"},
		{"equity", func(s *Snapshot) { s.Portfolio.Equity = nil }, "G17"},
		{"daily_loss", func(s *Snapshot) { s.Portfolio.DailyLossPct = nil }, "G19"},
		{"drawdown", func(s *Snapshot) { s.Portfolio.DrawdownPct = nil }, "G20"},
		{"var", func(s *Snapshot) { s.Portfolio.VarPct = nil }, "G21"},
		{"correlation", func(s *Snapshot) { s.Portfolio.Correlation = nil }, "G22"},
		{"total_open_risk", func(s *Snapshot) { s.Portfolio.TotalOpenRiskPct = nil }, "G22"},
		{"pending_notional", func(s *Snapshot) { s.Portfolio.PendingOrderNotional = nil }, "G17"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := baseline()
			tc.mutate(&s)
			d := mustEval(t, s)
			if g := gateByID(t, d, tc.gate); g.Status != GateUnknown {
				t.Fatalf("%s=%s, want UNKNOWN", tc.gate, g.Status)
			}
			assertRejected(t, d)
		})
	}
}

func TestNegativeAndNonFiniteMagnitudesFailClosed(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Snapshot)
		gate   string
	}{
		{"age_neg", func(s *Snapshot) { s.Market.AgeMs = fp(-1) }, "G03"},
		{"spread_neg", func(s *Snapshot) { s.Market.SpreadBps = fp(-1) }, "G08"},
		{"slippage_neg", func(s *Snapshot) { s.Market.ExpectedSlippageBps = fp(-1) }, "G10"},
		{"liquidity_neg", func(s *Snapshot) { s.Market.LiquidityAvailableNotional = fp(-1) }, "G09"},
		{"fee_neg", func(s *Snapshot) { s.Trade.FeeBps = fp(-1) }, "G15"},
		{"confidence_over_1", func(s *Snapshot) { s.Strategy.Confidence = fp(1.5) }, "G14"},
		{"daily_loss_neg", func(s *Snapshot) { s.Portfolio.DailyLossPct = fp(-0.01) }, "G19"},
		{"drawdown_neg", func(s *Snapshot) { s.Portfolio.DrawdownPct = fp(-0.01) }, "G20"},
		{"var_neg", func(s *Snapshot) { s.Portfolio.VarPct = fp(-0.01) }, "G21"},
		{"cvar_neg", func(s *Snapshot) { s.Portfolio.CvarPct = fp(-0.01) }, "G21"},
		{"concentration_neg", func(s *Snapshot) { s.Portfolio.ConcentrationPct = fp(-0.01) }, "G21"},
		{"total_open_risk_neg", func(s *Snapshot) { s.Portfolio.TotalOpenRiskPct = fp(-0.01) }, "G22"},
		{"spread_nan", func(s *Snapshot) { s.Market.SpreadBps = fp(math.NaN()) }, "G08"},
		{"equity_inf", func(s *Snapshot) { s.Portfolio.Equity = fp(math.Inf(1)) }, "G17"},
		{"confidence_nan", func(s *Snapshot) { s.Strategy.Confidence = fp(math.NaN()) }, "G14"},
		{"health_unknown_str", func(s *Snapshot) { s.Strategy.Health = sp("sleeping") }, "G13"},
		{"side_unknown_str", func(s *Snapshot) { s.Trade.Side = sp("HOLD") }, "G16"},
		{"stop_widening", func(s *Snapshot) { s.Trade.StopTightenOnly = bp(false) }, "G16"},
		{"evidence_invalid", func(s *Snapshot) { s.Strategy.EvidenceValid = bp(false) }, "G14"},
		{"future_dated", func(s *Snapshot) { s.Market.FutureDated = bp(true) }, "G03"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := baseline()
			tc.mutate(&s)
			d := mustEval(t, s)
			if g := gateByID(t, d, tc.gate); g.Status == GatePass {
				t.Fatalf("%s PASS, want fail-closed", tc.gate)
			}
			assertRejected(t, d)
		})
	}
}

func TestG15StrictEdgeThreshold(t *testing.T) {
	threshold := 5.0 + 2 + 3 + DefaultConfig().MinimumSafetyEdgeBps
	s := baseline()
	s.Trade.GrossEdgeBps = fp(threshold)
	if g := gateByID(t, mustEval(t, s), "G15"); g.Status != GateBlock {
		t.Fatalf("equal edge G15=%s, want BLOCK (strict >)", g.Status)
	}
	s.Trade.GrossEdgeBps = fp(threshold + 0.01)
	if g := gateByID(t, mustEval(t, s), "G15"); g.Status != GatePass {
		t.Fatalf("above edge G15=%s, want PASS", g.Status)
	}
}

func TestG22AggregateOpenRiskAfterProposedTrade(t *testing.T) {
	s := baseline()
	s.Portfolio.TotalOpenRiskPct = fp(0.059)
	d := mustEval(t, s)
	if d.ProposedRiskPct <= 0 {
		t.Fatalf("proposed risk = %v, want > 0", d.ProposedRiskPct)
	}
	if g := gateByID(t, d, "G22"); g.Status != GateBlock {
		t.Fatalf("G22=%s, want BLOCK", g.Status)
	}
	assertRejected(t, d)
}

func TestSizingReservesGrossAndPendingNotional(t *testing.T) {
	s := baseline()
	capNotional := *s.Portfolio.Equity * DefaultConfig().MaxLeverage
	s.Portfolio.GrossOpenNotional = fp(capNotional * 0.5)
	s.Portfolio.PendingOrderNotional = fp(capNotional * 0.5)
	assertRejected(t, mustEval(t, s))

	// Partial reservation caps quantity by leverage, not risk budget:
	// maxNotional = 10000-9000 = 1000 => qty 10 at entry 100.
	s = baseline()
	s.Portfolio.GrossOpenNotional = fp(9000)
	d := mustEval(t, s)
	if d.Status != StatusAllow || d.ApprovedQuantity != 10 || d.ApprovedNotional != 1000 {
		t.Fatalf("leverage-capped sizing: %+v", d)
	}
}

func TestSellSideStopAndSizing(t *testing.T) {
	s := baseline()
	s.Trade.Side = sp("SELL")
	s.Trade.StopPrice = fp(101)
	d := mustEval(t, s)
	if d.Status != StatusAllow || d.ApprovedQuantity != 25 {
		t.Fatalf("SELL baseline: %+v", d)
	}
	s.Trade.StopPrice = fp(99) // wrong side for SELL
	d = mustEval(t, s)
	if g := gateByID(t, d, "G16"); g.Status != GateBlock {
		t.Fatalf("SELL wrong-side stop G16=%s, want BLOCK", g.Status)
	}
	assertRejected(t, d)
}

// Port of the TS one-ULP boundary test.
func TestQuantityStepULPBoundary(t *testing.T) {
	cfg := DefaultConfig()
	cfg.QuantityStep = 0.000001
	cfg.MaxRiskPerTradePct = 0.000012831599999999999
	d, err := Evaluate(baseline(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusAllow || d.ApprovedQuantity != 0.128315 {
		t.Fatalf("status=%s qty=%v, want ALLOW/0.128315", d.Status, d.ApprovedQuantity)
	}
	if d.ApprovedNotional < 12.8315 || d.ApprovedNotional-12.8315 > 1e-9 {
		t.Fatalf("notional=%v, want ceiling of 12.8315 within 1e-9", d.ApprovedNotional)
	}
	if d.ProposedRiskPct > cfg.MaxRiskPerTradePct {
		t.Fatalf("risk %v exceeds cap %v", d.ProposedRiskPct, cfg.MaxRiskPerTradePct)
	}
}

func TestStructuralDefectsErrorFailClosed(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Snapshot)
		cfg    func(*Config)
	}{
		{"bad_market_hash", func(s *Snapshot) { s.MarketSnapshotHash = "sha256:deadbeef" }, nil},
		{"bad_risk_hash", func(s *Snapshot) { s.RiskSnapshotHash = strings.Repeat("b", 64) }, nil},
		{"uppercase_hash", func(s *Snapshot) { s.MarketSnapshotHash = "sha256:" + strings.Repeat("A", 64) }, nil},
		{"version_2", func(s *Snapshot) { s.Version = 2 }, nil},
		{"version_0", func(s *Snapshot) { s.Version = 0 }, nil},
		{"negative_time", func(s *Snapshot) { s.ObservedAtMs = -1 }, nil},
		{"empty_config_version", func(s *Snapshot) { s.ConfigVersion = "" }, nil},
		{"long_config_version", func(s *Snapshot) { s.ConfigVersion = strings.Repeat("x", 65) }, nil},
		{"zero_quantity_step", nil, func(c *Config) { c.QuantityStep = 0 }},
		{"confidence_over_1_cfg", nil, func(c *Config) { c.MinimumConfidence = 1.1 }},
		{"negative_spread_cfg", nil, func(c *Config) { c.MaxSpreadBps = -1 }},
		{"nan_cfg", nil, func(c *Config) { c.MaxLeverage = math.NaN() }},
		{"zero_risk_cfg", nil, func(c *Config) { c.MaxRiskPerTradePct = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, cfg := baseline(), DefaultConfig()
			if tc.mutate != nil {
				tc.mutate(&s)
			}
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			d, err := Evaluate(s, cfg)
			if err == nil {
				t.Fatalf("expected error, got decision %+v", d)
			}
			assertRejected(t, d)
		})
	}
}

func TestDeterministic(t *testing.T) {
	a := mustEval(t, baseline())
	b := mustEval(t, baseline())
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("non-deterministic:\n%+v\n%+v", a, b)
	}
}

func baselineJSON(t *testing.T) map[string]any {
	t.Helper()
	data, err := json.Marshal(baseline())
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDecodeSnapshotRoundTrip(t *testing.T) {
	data, err := json.Marshal(baseline())
	if err != nil {
		t.Fatal(err)
	}
	s, err := DecodeSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	d := mustEval(t, s)
	if d.Status != StatusAllow || !d.ExecutionAllowed {
		t.Fatalf("round-trip decision: %+v", d)
	}
	// JSON null authority decodes to nil and blocks at its gate.
	m := baselineJSON(t)
	m["broker"].(map[string]any)["healthy"] = nil
	data, _ = json.Marshal(m)
	s, err = DecodeSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	d = mustEval(t, s)
	if g := gateByID(t, d, "G06"); g.Status != GateUnknown {
		t.Fatalf("null broker G06=%s, want UNKNOWN", g.Status)
	}
	assertRejected(t, d)
}

func TestDecodeSnapshotMalformed(t *testing.T) {
	mutate := func(fn func(map[string]any)) []byte {
		m := baselineJSON(t)
		fn(m)
		data, _ := json.Marshal(m)
		return data
	}
	valid, _ := json.Marshal(baseline())
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", []byte{}},
		{"not_json", []byte("nope")},
		{"array", []byte("[]")},
		{"null_doc", []byte("null")},
		{"trailing", append(append([]byte{}, valid...), []byte(" {}")...)},
		{"unknown_top_field", mutate(func(m map[string]any) { m["live_unlock"] = true })},
		{"unknown_nested_field", mutate(func(m map[string]any) { m["market"].(map[string]any)["extra"] = 1 })},
		{"missing_top_field", mutate(func(m map[string]any) { delete(m, "portfolio") })},
		{"missing_nested_field", mutate(func(m map[string]any) { delete(m["trade"].(map[string]any), "fee_bps") })},
		{"bool_as_string", mutate(func(m map[string]any) { m["kill_switch_active"] = "false" })},
		{"number_as_string", mutate(func(m map[string]any) { m["portfolio"].(map[string]any)["equity"] = "10000" })},
		{"bool_as_number", mutate(func(m map[string]any) { m["broker"].(map[string]any)["healthy"] = 1 })},
		{"version_as_string", mutate(func(m map[string]any) { m["version"] = "1" })},
		{"fractional_observed_at", mutate(func(m map[string]any) { m["observed_at_ms"] = 1.5 })},
		{"section_as_null", mutate(func(m map[string]any) { m["market"] = nil })},
		{"section_as_array", mutate(func(m map[string]any) { m["trade"] = []any{} })},
		{"environment_as_number", mutate(func(m map[string]any) { m["environment"] = 3 })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if s, err := DecodeSnapshot(tc.data); err == nil {
				d, evalErr := EvaluateDefault(s)
				t.Fatalf("expected decode error, got snapshot %+v decision %+v err %v", s, d, evalErr)
			}
		})
	}
}

// A LIVE snapshot arriving over JSON can never execute, whatever it claims.
func TestDecodeLiveSnapshotNeverExecutes(t *testing.T) {
	m := baselineJSON(t)
	m["environment"] = "LIVE_FULL"
	data, _ := json.Marshal(m)
	s, err := DecodeSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	assertRejected(t, mustEval(t, s))
}
