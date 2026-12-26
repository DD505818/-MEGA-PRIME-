// Package aegis implements the canonical AEGIS 22-gate risk evaluator in Go.
//
// It is a faithful port of the TypeScript reference evaluator
// (omega-prime-delta/api/engine/aegis-22.ts in the delta tree) over the
// authority snapshot described by schemas/aegis-authority-snapshot.schema.json,
// with the PR #213 hardening posture preserved and strengthened:
//
//   - PAPER-only, fail-closed: execution is allowed only when the environment
//     is PAPER and all 22 gates PASS. LIVE_SAFE / LIVE_FULL are always blocked
//     at G01, even if a caller-supplied Config lists them as allowed; no
//     configuration reachable through this package can authorize live trading.
//   - UNKNOWN authority (a nil / JSON null field) is preserved for
//     observability but behaves exactly like BLOCK for execution.
//   - Type-strict input: DecodeSnapshot rejects unknown fields, wrong JSON
//     types, trailing data, and missing required keys. Structurally invalid
//     snapshots or configs return an error together with a REJECT decision
//     whose ExecutionAllowed is false and approved quantity/notional are 0.
//   - Deterministic and pure: no clock, randomness, I/O, credentials, broker
//     access, or order authority. An ALLOW decision is a PAPER research
//     ceiling only; it never submits or authorizes a broker order, and no LLM
//     output is an input to this package.
//
// Deliberate fail-closed hardenings relative to the TS reference (all aligned
// with the JSON schema bounds, which the TS evaluator only partially checks):
// confidence outside [0,1], negative daily loss, negative available
// liquidity, and unrecognized strategy-health / trade-side strings BLOCK at
// their owning gate instead of passing.
package aegis

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Environment is the execution environment claimed by the snapshot.
type Environment string

const (
	EnvBacktest Environment = "BACKTEST"
	EnvPaper    Environment = "PAPER"
	EnvShadow   Environment = "SHADOW"
	EnvLiveSafe Environment = "LIVE_SAFE"
	EnvLiveFull Environment = "LIVE_FULL"
)

// GateStatus is the outcome of a single gate.
type GateStatus string

const (
	GatePass    GateStatus = "PASS"
	GateBlock   GateStatus = "BLOCK"
	GateUnknown GateStatus = "UNKNOWN"
)

// DecisionStatus is the overall evaluator outcome.
type DecisionStatus string

const (
	StatusAllow   DecisionStatus = "ALLOW"
	StatusObserve DecisionStatus = "OBSERVE"
	StatusReject  DecisionStatus = "REJECT"
)

// Snapshot is the server-sourced authority snapshot. Pointer fields are
// nullable authority: nil means UNKNOWN and must block execution.
type Snapshot struct {
	Version            int         `json:"version"`
	ConfigVersion      string      `json:"config_version"`
	ObservedAtMs       int64       `json:"observed_at_ms"`
	MarketSnapshotHash string      `json:"market_snapshot_hash"`
	RiskSnapshotHash   string      `json:"risk_snapshot_hash"`
	Environment        Environment `json:"environment"`
	KillSwitchActive   *bool       `json:"kill_switch_active"`
	Market             Market      `json:"market"`
	Broker             Broker      `json:"broker"`
	Audit              Audit       `json:"audit"`
	Strategy           Strategy    `json:"strategy"`
	Trade              Trade       `json:"trade"`
	Portfolio          Portfolio   `json:"portfolio"`
}

type Market struct {
	AgeMs                      *float64 `json:"age_ms"`
	FutureDated                *bool    `json:"future_dated"`
	SequenceIntegrity          *bool    `json:"sequence_integrity"`
	SessionAllowed             *bool    `json:"session_allowed"`
	SpreadBps                  *float64 `json:"spread_bps"`
	LiquidityAvailableNotional *float64 `json:"liquidity_available_notional"`
	ExpectedSlippageBps        *float64 `json:"expected_slippage_bps"`
	VolatilityPermitted        *bool    `json:"volatility_permitted"`
	MacroRiskPermitted         *bool    `json:"macro_risk_permitted"`
}

type Broker struct {
	Healthy *bool `json:"healthy"`
}

type Audit struct {
	Available *bool `json:"available"`
}

type Strategy struct {
	Health        *string  `json:"health"`
	Confidence    *float64 `json:"confidence"`
	EvidenceValid *bool    `json:"evidence_valid"`
}

type Trade struct {
	Side            *string  `json:"side"`
	EntryPrice      *float64 `json:"entry_price"`
	StopPrice       *float64 `json:"stop_price"`
	StopTightenOnly *bool    `json:"stop_tighten_only"`
	GrossEdgeBps    *float64 `json:"gross_edge_bps"`
	FeeBps          *float64 `json:"fee_bps"`
}

type Portfolio struct {
	Equity               *float64 `json:"equity"`
	DailyLossPct         *float64 `json:"daily_loss_pct"`
	DrawdownPct          *float64 `json:"drawdown_pct"`
	VarPct               *float64 `json:"var_pct"`
	CvarPct              *float64 `json:"cvar_pct"`
	ConcentrationPct     *float64 `json:"concentration_pct"`
	Correlation          *float64 `json:"correlation"`
	TotalOpenRiskPct     *float64 `json:"total_open_risk_pct"`
	GrossOpenNotional    *float64 `json:"gross_open_notional"`
	PendingOrderNotional *float64 `json:"pending_order_notional"`
}

// Config holds the gate thresholds. Percentages are fractions (0.0025 =
// 0.25% of equity), matching the TS reference.
type Config struct {
	// AllowedEnvironments lists environments that may pass G01. LIVE_SAFE and
	// LIVE_FULL entries are ignored: live modes are hard-blocked regardless.
	AllowedEnvironments  []Environment
	MaxMarketAgeMs       float64
	MaxSpreadBps         float64
	MaxSlippageBps       float64
	MinimumConfidence    float64
	MinimumSafetyEdgeBps float64
	MaxRiskPerTradePct   float64
	MaxLeverage          float64
	MaxDailyLossPct      float64
	MaxDrawdownPct       float64
	MaxVarPct            float64
	MaxCvarPct           float64
	MaxConcentrationPct  float64
	MaxCorrelation       float64
	MaxTotalOpenRiskPct  float64
	QuantityStep         float64
}

// DefaultConfig returns the canonical PAPER defaults: risk/leverage/daily-loss/
// drawdown caps from CANONICAL_RISK_POLICY.paper (0.25% risk, 1.0x leverage,
// 1.50% daily loss, 4.00% drawdown), the rest as in DEFAULT_AEGIS_22_CONFIG.
// LIVE modes are absent and cannot be enabled through Config.
func DefaultConfig() Config {
	return Config{
		AllowedEnvironments:  []Environment{EnvBacktest, EnvPaper, EnvShadow},
		MaxMarketAgeMs:       750,
		MaxSpreadBps:         20,
		MaxSlippageBps:       30,
		MinimumConfidence:    0.65,
		MinimumSafetyEdgeBps: 1,
		MaxRiskPerTradePct:   0.0025,
		MaxLeverage:          1,
		MaxDailyLossPct:      0.015,
		MaxDrawdownPct:       0.04,
		MaxVarPct:            0.05,
		MaxCvarPct:           0.075,
		MaxConcentrationPct:  0.10,
		MaxCorrelation:       0.70,
		MaxTotalOpenRiskPct:  0.06,
		QuantityStep:         0.000001,
	}
}

// GateResult is one gate's outcome. Gates are always reported G01..G22 in order.
type GateResult struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	Status GateStatus `json:"status"`
	Reason string     `json:"reason"`
}

// Decision is the evaluator output. ExecutionAllowed is true only for a PAPER
// snapshot with all 22 gates PASS; it is a PAPER ceiling, never live authority.
type Decision struct {
	Status             DecisionStatus `json:"status"`
	ExecutionAllowed   bool           `json:"execution_allowed"`
	ApprovedQuantity   float64        `json:"approved_quantity"`
	ApprovedNotional   float64        `json:"approved_notional"`
	ProposedRiskPct    float64        `json:"proposed_risk_pct"`
	Gates              []GateResult   `json:"gates"`
	ConfigVersion      string         `json:"config_version"`
	MarketSnapshotHash string         `json:"market_snapshot_hash"`
	RiskSnapshotHash   string         `json:"risk_snapshot_hash"`
	ObservedAtMs       int64          `json:"observed_at_ms"`
	Reason             string         `json:"reason"`
}

var gateNames = [22][2]string{
	{"G01", "Environment / mode"},
	{"G02", "Global kill-switch"},
	{"G03", "Market-data freshness"},
	{"G04", "Sequence / market-integrity"},
	{"G05", "Session / market-policy"},
	{"G06", "Broker / venue health"},
	{"G07", "Audit / TruthCore availability"},
	{"G08", "Spread"},
	{"G09", "Liquidity / depth"},
	{"G10", "Slippage / implementation-shortfall"},
	{"G11", "Volatility / circuit-breaker"},
	{"G12", "Macro / news / event-risk"},
	{"G13", "Strategy / agent health"},
	{"G14", "Confidence / evidence"},
	{"G15", "Net edge"},
	{"G16", "Stop integrity"},
	{"G17", "Position size / risk-per-trade"},
	{"G18", "Leverage / notional"},
	{"G19", "Daily loss"},
	{"G20", "Portfolio drawdown"},
	{"G21", "VaR / CVaR + concentration"},
	{"G22", "Correlation / total-open-risk"},
}

var sha256Re = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

const (
	maxDecimalStepPlaces = 12
	notionalGuardULPs    = 16
)

func finite(v *float64) bool {
	return v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0)
}

func decimalPlaces(value float64) int {
	text := strings.ToLower(strconv.FormatFloat(value, 'g', -1, 64))
	coefficient, exponentText, hasExponent := strings.Cut(text, "e")
	exponent := 0
	if hasExponent {
		exponent, _ = strconv.Atoi(exponentText)
	}
	fraction := 0
	if _, frac, ok := strings.Cut(coefficient, "."); ok {
		fraction = len(frac)
	}
	if places := fraction - exponent; places > 0 {
		return places
	}
	return 0
}

// floorToStep floors to the configured quantity step using integer decimal
// units. The tiny quotient tolerance corrects IEEE-754 representation noise
// only; a genuinely sub-step quantity is still floored and caps are rechecked.
func floorToStep(value, step float64) (float64, error) {
	decimals := decimalPlaces(step)
	if decimals > maxDecimalStepPlaces {
		return 0, errors.New("aegis: quantityStep has unsupported decimal precision")
	}
	scale := math.Pow(10, float64(decimals))
	stepUnits := math.Round(step * scale)
	scaledValue := value * scale
	if stepUnits <= 0 || stepUnits > 1<<53 || math.IsNaN(scaledValue) || math.IsInf(scaledValue, 0) {
		return 0, errors.New("aegis: quantityStep cannot be represented safely")
	}
	quotient := scaledValue / stepUnits
	nearest := math.Round(quotient)
	tolerance := math.Max(1e-9, math.Abs(quotient)*2.220446049250313e-16*8)
	wholeSteps := math.Floor(quotient)
	if math.Abs(quotient-nearest) <= tolerance {
		wholeSteps = nearest
	}
	units := wholeSteps * stepUnits
	if math.Abs(units) > 1<<53 {
		return 0, errors.New("aegis: sized quantity exceeds safe decimal range")
	}
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(units/scale, 'f', decimals, 64), 64)
	if err != nil {
		return 0, errors.New("aegis: sized quantity cannot be normalized")
	}
	return rounded, nil
}

// approvalNotionalCeiling returns an explicit approval ceiling that cannot be
// understated solely by a binary floating-point multiply.
func approvalNotionalCeiling(value float64) (float64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0, errors.New("aegis: approved notional is invalid")
	}
	errorBound := math.Abs(value) * 2.220446049250313e-16 * notionalGuardULPs
	decimals := 12
	for decimals > -6 && math.Pow(10, float64(-decimals)) < errorBound {
		decimals--
	}
	unit := math.Pow(10, float64(-decimals))
	if math.IsInf(unit, 0) || unit < errorBound {
		return 0, errors.New("aegis: approved notional exceeds safe decimal range")
	}
	scale := math.Pow(10, float64(decimals))
	ceiling := math.Ceil(value*scale) / scale
	if math.IsNaN(ceiling) || math.IsInf(ceiling, 0) || ceiling <= 0 {
		return 0, errors.New("aegis: approved notional ceiling is invalid")
	}
	return ceiling, nil
}

func validateConfig(cfg Config) error {
	numeric := []float64{
		cfg.MaxMarketAgeMs, cfg.MaxSpreadBps, cfg.MaxSlippageBps,
		cfg.MinimumConfidence, cfg.MinimumSafetyEdgeBps, cfg.MaxRiskPerTradePct,
		cfg.MaxLeverage, cfg.MaxDailyLossPct, cfg.MaxDrawdownPct,
		cfg.MaxVarPct, cfg.MaxCvarPct, cfg.MaxConcentrationPct,
		cfg.MaxCorrelation, cfg.MaxTotalOpenRiskPct, cfg.QuantityStep,
	}
	for _, v := range numeric {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return errors.New("aegis: configuration must be finite and non-negative")
		}
	}
	if cfg.QuantityStep <= 0 || cfg.MaxRiskPerTradePct <= 0 || cfg.MaxLeverage <= 0 {
		return errors.New("aegis: sizing configuration must be positive")
	}
	if cfg.MinimumConfidence > 1 || cfg.MaxCorrelation > 1 {
		return errors.New("aegis: bounded ratios exceed 1")
	}
	if decimalPlaces(cfg.QuantityStep) > maxDecimalStepPlaces {
		return errors.New("aegis: quantityStep has unsupported decimal precision")
	}
	return nil
}

func gate(idx int, status GateStatus, reason string) GateResult {
	return GateResult{ID: gateNames[idx][0], Name: gateNames[idx][1], Status: status, Reason: reason}
}

func boolGate(idx int, value *bool, passWhen bool, blockReason string) GateResult {
	if value == nil {
		return gate(idx, GateUnknown, gateNames[idx][1]+" authority is unavailable")
	}
	if *value == passWhen {
		return gate(idx, GatePass, gateNames[idx][1]+" passed")
	}
	return gate(idx, GateBlock, blockReason)
}

type sizing struct {
	quantity float64
	notional float64
	riskPct  float64
}

func computeSizing(s Snapshot, cfg Config) (*sizing, error) {
	entry, stop, equity := s.Trade.EntryPrice, s.Trade.StopPrice, s.Portfolio.Equity
	if !finite(entry) || !finite(stop) || !finite(equity) || *entry <= 0 || *stop <= 0 || *equity <= 0 {
		return nil, nil
	}
	riskPerUnit := math.Abs(*entry - *stop)
	if math.IsInf(riskPerUnit, 0) || riskPerUnit <= 0 {
		return nil, nil
	}
	riskBudget := *equity * cfg.MaxRiskPerTradePct
	gross, pending := s.Portfolio.GrossOpenNotional, s.Portfolio.PendingOrderNotional
	if !finite(gross) || !finite(pending) || *gross < 0 || *pending < 0 {
		return nil, nil
	}
	maxNotional := *equity*cfg.MaxLeverage - *gross - *pending
	if maxNotional <= 0 {
		return nil, nil
	}
	quantity, err := floorToStep(math.Min(riskBudget/riskPerUnit, maxNotional / *entry), cfg.QuantityStep)
	if err != nil {
		return nil, err
	}
	if quantity <= 0 || math.IsInf(quantity, 0) {
		return nil, nil
	}
	// Recheck exact policy inequalities after decimal normalization; step down
	// rather than weakening the risk or leverage cap.
	if quantity*riskPerUnit > riskBudget || quantity**entry > maxNotional {
		if quantity, err = floorToStep(quantity-cfg.QuantityStep, cfg.QuantityStep); err != nil {
			return nil, err
		}
	}
	if quantity <= 0 {
		return nil, nil
	}
	notional, err := approvalNotionalCeiling(quantity * *entry)
	if err != nil {
		return nil, err
	}
	if notional > maxNotional {
		if quantity, err = floorToStep(quantity-cfg.QuantityStep, cfg.QuantityStep); err != nil {
			return nil, err
		}
		if quantity <= 0 {
			return nil, nil
		}
		if notional, err = approvalNotionalCeiling(quantity * *entry); err != nil {
			return nil, err
		}
	}
	if notional > maxNotional || quantity*riskPerUnit > riskBudget {
		return nil, nil
	}
	return &sizing{quantity: quantity, notional: notional, riskPct: quantity * riskPerUnit / *equity}, nil
}

func reject(s Snapshot, reason string) Decision {
	return Decision{
		Status:             StatusReject,
		ExecutionAllowed:   false,
		Gates:              []GateResult{},
		ConfigVersion:      s.ConfigVersion,
		MarketSnapshotHash: s.MarketSnapshotHash,
		RiskSnapshotHash:   s.RiskSnapshotHash,
		ObservedAtMs:       s.ObservedAtMs,
		Reason:             reason,
	}
}

// Evaluate runs all 22 gates over a server-sourced snapshot. Structural
// defects (bad version/hashes/config_version/time/config) return an error
// plus a fail-closed REJECT decision; per-gate authority defects are reported
// as BLOCK/UNKNOWN gates inside a REJECT decision with no error.
func Evaluate(s Snapshot, cfg Config) (Decision, error) {
	if err := validateConfig(cfg); err != nil {
		return reject(s, err.Error()), err
	}
	if s.Version != 1 {
		err := fmt.Errorf("aegis: unsupported snapshot version %d", s.Version)
		return reject(s, err.Error()), err
	}
	if s.ObservedAtMs < 0 {
		err := errors.New("aegis: invalid authoritative snapshot time")
		return reject(s, err.Error()), err
	}
	if !sha256Re.MatchString(s.MarketSnapshotHash) || !sha256Re.MatchString(s.RiskSnapshotHash) {
		err := errors.New("aegis: authoritative snapshot hashes are invalid")
		return reject(s, err.Error()), err
	}
	if s.ConfigVersion == "" || len(s.ConfigVersion) > 64 {
		err := errors.New("aegis: config_version is required (1-64 chars)")
		return reject(s, err.Error()), err
	}

	size, err := computeSizing(s, cfg)
	if err != nil {
		return reject(s, err.Error()), err
	}

	gates := make([]GateResult, 0, 22)

	// G01: LIVE modes are hard-blocked regardless of Config (LIVE LOCKED).
	live := s.Environment == EnvLiveSafe || s.Environment == EnvLiveFull
	allowed := false
	for _, env := range cfg.AllowedEnvironments {
		if env == s.Environment && !live {
			allowed = true
		}
	}
	switch {
	case live:
		gates = append(gates, gate(0, GateBlock, string(s.Environment)+" is locked: live execution is not certified or enabled"))
	case allowed:
		gates = append(gates, gate(0, GatePass, string(s.Environment)+" is enabled by configuration"))
	default:
		gates = append(gates, gate(0, GateBlock, string(s.Environment)+" is not enabled by configuration"))
	}

	// G02
	switch {
	case s.KillSwitchActive == nil:
		gates = append(gates, gate(1, GateUnknown, "kill-switch authority is unavailable"))
	case *s.KillSwitchActive:
		gates = append(gates, gate(1, GateBlock, "global kill switch is active"))
	default:
		gates = append(gates, gate(1, GatePass, "global kill switch is clear"))
	}

	// G03
	switch {
	case !finite(s.Market.AgeMs) || s.Market.FutureDated == nil:
		gates = append(gates, gate(2, GateUnknown, "market freshness authority is incomplete"))
	case *s.Market.FutureDated || *s.Market.AgeMs < 0 || *s.Market.AgeMs > cfg.MaxMarketAgeMs:
		gates = append(gates, gate(2, GateBlock, "market data age is invalid, stale, or future-dated"))
	default:
		gates = append(gates, gate(2, GatePass, "market data freshness is within policy"))
	}

	gates = append(gates, boolGate(3, s.Market.SequenceIntegrity, true, "market sequence integrity failed"))
	gates = append(gates, boolGate(4, s.Market.SessionAllowed, true, "session or market policy blocks the trade"))
	gates = append(gates, boolGate(5, s.Broker.Healthy, true, "broker or venue is degraded/disconnected"))
	gates = append(gates, boolGate(6, s.Audit.Available, true, "TruthCore/audit persistence is unavailable"))

	// G08
	switch {
	case !finite(s.Market.SpreadBps):
		gates = append(gates, gate(7, GateUnknown, "authoritative spread is unavailable"))
	case *s.Market.SpreadBps < 0 || *s.Market.SpreadBps > cfg.MaxSpreadBps:
		gates = append(gates, gate(7, GateBlock, "spread is negative or exceeds configured maximum"))
	default:
		gates = append(gates, gate(7, GatePass, "spread is within configured maximum"))
	}

	// G09
	switch {
	case size == nil || !finite(s.Market.LiquidityAvailableNotional):
		gates = append(gates, gate(8, GateUnknown, "liquidity or derived approved notional is unavailable"))
	case *s.Market.LiquidityAvailableNotional < 0 || size.notional > *s.Market.LiquidityAvailableNotional:
		gates = append(gates, gate(8, GateBlock, "approved notional exceeds available policy-qualified liquidity"))
	default:
		gates = append(gates, gate(8, GatePass, "approved notional fits policy-qualified liquidity"))
	}

	// G10
	switch {
	case !finite(s.Market.ExpectedSlippageBps):
		gates = append(gates, gate(9, GateUnknown, "slippage estimate is unavailable"))
	case *s.Market.ExpectedSlippageBps < 0 || *s.Market.ExpectedSlippageBps > cfg.MaxSlippageBps:
		gates = append(gates, gate(9, GateBlock, "expected slippage is negative or exceeds configured maximum"))
	default:
		gates = append(gates, gate(9, GatePass, "expected slippage is within policy"))
	}

	gates = append(gates, boolGate(10, s.Market.VolatilityPermitted, true, "volatility/circuit-breaker policy blocks the trade"))
	gates = append(gates, boolGate(11, s.Market.MacroRiskPermitted, true, "macro/news/event-risk policy blocks the trade"))

	// G13
	switch {
	case s.Strategy.Health == nil:
		gates = append(gates, gate(12, GateUnknown, "strategy/agent health is unavailable"))
	case *s.Strategy.Health != "active":
		gates = append(gates, gate(12, GateBlock, "strategy/agent state is "+*s.Strategy.Health))
	default:
		gates = append(gates, gate(12, GatePass, "strategy/agent is active and verified"))
	}

	// G14
	switch {
	case !finite(s.Strategy.Confidence) || s.Strategy.EvidenceValid == nil:
		gates = append(gates, gate(13, GateUnknown, "confidence/evidence authority is incomplete"))
	case !*s.Strategy.EvidenceValid || *s.Strategy.Confidence < cfg.MinimumConfidence ||
		*s.Strategy.Confidence < 0 || *s.Strategy.Confidence > 1:
		gates = append(gates, gate(13, GateBlock, "confidence/evidence does not meet policy"))
	default:
		gates = append(gates, gate(13, GatePass, "confidence/evidence meets policy"))
	}

	// G15: gross edge must strictly clear fee + spread + slippage + safety.
	edgeInputs := []*float64{s.Trade.GrossEdgeBps, s.Trade.FeeBps, s.Market.SpreadBps, s.Market.ExpectedSlippageBps}
	edgeComplete, negativeCost := true, false
	for i, v := range edgeInputs {
		if !finite(v) {
			edgeComplete = false
		} else if i > 0 && *v < 0 {
			negativeCost = true
		}
	}
	switch {
	case !edgeComplete:
		gates = append(gates, gate(14, GateUnknown, "net-edge cost inputs are incomplete"))
	case negativeCost:
		gates = append(gates, gate(14, GateBlock, "net-edge cost inputs cannot be negative"))
	case *s.Trade.GrossEdgeBps > *s.Trade.FeeBps+*s.Market.SpreadBps+*s.Market.ExpectedSlippageBps+cfg.MinimumSafetyEdgeBps:
		gates = append(gates, gate(14, GatePass, "gross edge clears fees, spread, slippage, and safety margin"))
	default:
		gates = append(gates, gate(14, GateBlock, "edge does not clear all implementation costs and safety margin"))
	}

	// G16
	switch {
	case s.Trade.Side == nil || !finite(s.Trade.EntryPrice) || !finite(s.Trade.StopPrice) || s.Trade.StopTightenOnly == nil:
		gates = append(gates, gate(15, GateUnknown, "stop authority is incomplete"))
	default:
		correctSide := (*s.Trade.Side == "BUY" && *s.Trade.StopPrice < *s.Trade.EntryPrice) ||
			(*s.Trade.Side == "SELL" && *s.Trade.StopPrice > *s.Trade.EntryPrice)
		if correctSide && *s.Trade.StopTightenOnly {
			gates = append(gates, gate(15, GatePass, "protective stop is valid and tighten-only"))
		} else {
			gates = append(gates, gate(15, GateBlock, "protective stop is invalid, missing directionality, or may widen"))
		}
	}

	// G17
	if size != nil {
		gates = append(gates, gate(16, GatePass, "quantity is derived from authoritative equity and stop distance"))
	} else {
		gates = append(gates, gate(16, GateUnknown, "authoritative equity/stop inputs cannot produce executable size"))
	}

	// G18
	switch {
	case size == nil || !finite(s.Portfolio.Equity) || !finite(s.Portfolio.GrossOpenNotional) || !finite(s.Portfolio.PendingOrderNotional):
		gates = append(gates, gate(17, GateUnknown, "leverage/notional authority is incomplete"))
	default:
		leverage := (size.notional + *s.Portfolio.GrossOpenNotional + *s.Portfolio.PendingOrderNotional) / *s.Portfolio.Equity
		if leverage <= cfg.MaxLeverage {
			gates = append(gates, gate(17, GatePass, "derived notional is within leverage cap"))
		} else {
			gates = append(gates, gate(17, GateBlock, "derived notional exceeds leverage cap"))
		}
	}

	// G19
	switch {
	case !finite(s.Portfolio.DailyLossPct):
		gates = append(gates, gate(18, GateUnknown, "daily-loss authority is unavailable"))
	case *s.Portfolio.DailyLossPct < 0 || *s.Portfolio.DailyLossPct >= cfg.MaxDailyLossPct:
		gates = append(gates, gate(18, GateBlock, "daily loss hard halt reached"))
	default:
		gates = append(gates, gate(18, GatePass, "daily loss is within limit"))
	}

	// G20
	switch {
	case !finite(s.Portfolio.DrawdownPct):
		gates = append(gates, gate(19, GateUnknown, "drawdown authority is unavailable"))
	case *s.Portfolio.DrawdownPct < 0 || *s.Portfolio.DrawdownPct >= cfg.MaxDrawdownPct:
		gates = append(gates, gate(19, GateBlock, "portfolio drawdown is invalid or hard halt reached"))
	default:
		gates = append(gates, gate(19, GatePass, "portfolio drawdown is within limit"))
	}

	// G21
	tail := []*float64{s.Portfolio.VarPct, s.Portfolio.CvarPct, s.Portfolio.ConcentrationPct}
	tailComplete := true
	for _, v := range tail {
		if !finite(v) {
			tailComplete = false
		}
	}
	switch {
	case !tailComplete:
		gates = append(gates, gate(20, GateUnknown, "tail-risk/concentration authority is incomplete"))
	case *s.Portfolio.VarPct < 0 || *s.Portfolio.CvarPct < 0 || *s.Portfolio.ConcentrationPct < 0 ||
		*s.Portfolio.VarPct >= cfg.MaxVarPct || *s.Portfolio.CvarPct >= cfg.MaxCvarPct ||
		*s.Portfolio.ConcentrationPct > cfg.MaxConcentrationPct:
		gates = append(gates, gate(20, GateBlock, "VaR/CVaR or concentration limit breached"))
	default:
		gates = append(gates, gate(20, GatePass, "VaR/CVaR and concentration are within limits"))
	}

	// G22
	switch {
	case !finite(s.Portfolio.Correlation) || !finite(s.Portfolio.TotalOpenRiskPct) || size == nil:
		gates = append(gates, gate(21, GateUnknown, "correlation/total-open-risk authority is incomplete"))
	case *s.Portfolio.TotalOpenRiskPct < 0 || math.Abs(*s.Portfolio.Correlation) > cfg.MaxCorrelation ||
		*s.Portfolio.TotalOpenRiskPct+size.riskPct > cfg.MaxTotalOpenRiskPct:
		gates = append(gates, gate(21, GateBlock, "correlation or aggregate open risk limit breached"))
	default:
		gates = append(gates, gate(21, GatePass, "correlation and aggregate open risk are within limits"))
	}

	if len(gates) != 22 {
		err := errors.New("aegis: 22 gate registry integrity failure")
		return reject(s, err.Error()), err
	}
	for i, g := range gates {
		if g.ID != gateNames[i][0] {
			err := errors.New("aegis: 22 gate registry integrity failure")
			return reject(s, err.Error()), err
		}
	}

	allPass := true
	var firstFailure *GateResult
	for i := range gates {
		if gates[i].Status != GatePass {
			allPass = false
			firstFailure = &gates[i]
			break
		}
	}
	observeOnly := s.Environment == EnvBacktest || s.Environment == EnvShadow

	decision := Decision{
		Gates:              gates,
		ConfigVersion:      s.ConfigVersion,
		MarketSnapshotHash: s.MarketSnapshotHash,
		RiskSnapshotHash:   s.RiskSnapshotHash,
		ObservedAtMs:       s.ObservedAtMs,
	}
	if size != nil {
		decision.ProposedRiskPct = size.riskPct
	}
	switch {
	case !allPass:
		decision.Status = StatusReject
		decision.Reason = firstFailure.ID + ": " + firstFailure.Reason
	case observeOnly:
		decision.Status = StatusObserve
		decision.Reason = "all gates pass; environment is observation-only"
	default:
		// Only PAPER can reach here: G01 blocks LIVE and unlisted environments,
		// and BACKTEST/SHADOW are observe-only above.
		decision.Status = StatusAllow
		decision.Reason = "all 22 authoritative gates pass"
	}
	decision.ExecutionAllowed = decision.Status == StatusAllow && s.Environment == EnvPaper
	if allPass && size != nil {
		decision.ApprovedQuantity = size.quantity
		decision.ApprovedNotional = size.notional
	}
	return decision, nil
}

// EvaluateDefault evaluates with DefaultConfig.
func EvaluateDefault(s Snapshot) (Decision, error) {
	return Evaluate(s, DefaultConfig())
}

var requiredKeys = map[string][]string{
	"":          {"version", "config_version", "observed_at_ms", "market_snapshot_hash", "risk_snapshot_hash", "environment", "kill_switch_active", "market", "broker", "audit", "strategy", "trade", "portfolio"},
	"market":    {"age_ms", "future_dated", "sequence_integrity", "session_allowed", "spread_bps", "liquidity_available_notional", "expected_slippage_bps", "volatility_permitted", "macro_risk_permitted"},
	"broker":    {"healthy"},
	"audit":     {"available"},
	"strategy":  {"health", "confidence", "evidence_valid"},
	"trade":     {"side", "entry_price", "stop_price", "stop_tighten_only", "gross_edge_bps", "fee_bps"},
	"portfolio": {"equity", "daily_loss_pct", "drawdown_pct", "var_pct", "cvar_pct", "concentration_pct", "correlation", "total_open_risk_pct", "gross_open_notional", "pending_order_notional"},
}

// DecodeSnapshot strictly decodes a snapshot JSON document: unknown fields,
// wrong types (e.g. a string where a boolean/number belongs), missing
// required keys, and trailing data are all errors. JSON null authority fields
// decode to nil pointers and fail closed at their gate in Evaluate.
func DecodeSnapshot(data []byte) (Snapshot, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return Snapshot{}, fmt.Errorf("aegis: invalid snapshot JSON: %w", err)
	}
	if raw == nil {
		return Snapshot{}, errors.New("aegis: snapshot must be a JSON object")
	}
	for section, keys := range requiredKeys {
		obj := raw
		if section != "" {
			sectionRaw, ok := raw[section]
			if !ok {
				return Snapshot{}, fmt.Errorf("aegis: snapshot missing required section %q", section)
			}
			obj = nil
			if err := json.Unmarshal(sectionRaw, &obj); err != nil || obj == nil {
				return Snapshot{}, fmt.Errorf("aegis: snapshot section %q must be a JSON object", section)
			}
		}
		for _, key := range keys {
			if _, ok := obj[key]; !ok {
				return Snapshot{}, fmt.Errorf("aegis: snapshot missing required field %q", strings.TrimPrefix(section+"."+key, "."))
			}
		}
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var s Snapshot
	if err := dec.Decode(&s); err != nil {
		return Snapshot{}, fmt.Errorf("aegis: invalid snapshot: %w", err)
	}
	if dec.More() {
		return Snapshot{}, errors.New("aegis: trailing data after snapshot JSON")
	}
	return s, nil
}
