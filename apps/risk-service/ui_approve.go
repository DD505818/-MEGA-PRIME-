package main

// PAPER UI order path — AEGIS approval issuance for UI-originated orders.
//
// Doctrine position (Devon's 2026-10-10 own-words amendment, split for safety):
// the UI may REQUEST a paper order; it never executes one. This endpoint is the
// request intake. It mints a signed, single-use, 60s-TTL AEGIS approval for a
// UI-originated signal after the full 14-gate validation — the identical
// authority chain agent signals travel (validate → issueApproval →
// recordApprovalIssued → VULTURE verifyApproval). There is no parallel,
// weaker, or bypass path: a UI order that fails any gate, the modelock, the
// rate limiter, or the audit is refused with an honest reason.
//
// Security properties:
//   - Operator JWT (role operator, aud "risk-service") via requireControlAuth —
//     the same control plane as /kill. Denials are audit-logged.
//   - modelock.AssertPaper() on EVERY request: PAPER_MODE=true required,
//     LIVE_TRADING_ENABLED=true vetoes unconditionally, anything else
//     fail-closed. A UI order can never authorize live execution because the
//     approval it carries is verified by VULTURE under the same lock, and
//     liveFill is a hard error.
//   - Untrusted-input treatment: strict field allowlist (symbol XBTUSD only,
//     side BUY/SELL, type MARKET/LIMIT, finite positive qty/price), a
//     per-order notional cap (fat-finger guard), and a token-bucket rate
//     limiter (2 req/s, burst 5) so a misbehaving UI cannot spam approvals.
//   - Origin tagging: strategy_id "UI_PAPER_MANUAL" + origin "UI_PAPER" are
//     forced server-side (never taken from the caller) for isolated P&L
//     attribution. The approval binds every execution-critical field; any
//     divergence at VULTURE is APPROVAL_FIELD_MISMATCH.
//   - Audit-or-no-trade: the approval is appended to the TruthCore hash chain
//     BEFORE it is returned. Append failure refuses the request.
//
// Explicit non-goals: no live path (the LIVE UI path is unbuilt and stays
// locked pending Devon's explicit informed confirmation + certification), no
// new agents, no order-type expansion beyond MARKET/LIMIT.

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/omega-prime-delta/modelock"
)

// ── UI-paper constants ──────────────────────────────────────────────────────
// Program scope is Kraken BTC/USD only; the UI path enforces it.

const (
	uiPaperSymbol     = "XBTUSD"
	uiPaperStrategyID = "UI_PAPER_MANUAL"
	uiPaperOrigin     = "UI_PAPER"
	uiPaperMode       = "paper"
)

// ── Tunables (env, with safe defaults) ──────────────────────────────────────

func uiApproveRatePerSec() float64 {
	if v := os.Getenv("PAPER_UI_RATE_PER_SEC"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			return n
		}
	}
	return 2
}

func uiApproveRateBurst() float64 {
	if v := os.Getenv("PAPER_UI_RATE_BURST"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			return n
		}
	}
	return 5
}

// uiApproveMaxNotionalUSD is the fat-finger guard: no single UI-originated
// order may exceed this notional. Default $5,000.
func uiApproveMaxNotionalUSD() float64 {
	if v := os.Getenv("PAPER_UI_MAX_NOTIONAL_USD"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			return n
		}
	}
	return 5000
}

// ── Token-bucket rate limiter ───────────────────────────────────────────────

type uiTokenBucket struct {
	mu       sync.Mutex
	tokens   float64
	last     time.Time
	rate     float64
	capacity float64
}

func newUITokenBucket(rate, capacity float64) *uiTokenBucket {
	return &uiTokenBucket{tokens: capacity, last: time.Now(), rate: rate, capacity: capacity}
}

func (b *uiTokenBucket) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.tokens += now.Sub(b.last).Seconds() * b.rate
	if b.tokens > b.capacity {
		b.tokens = b.capacity
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// uiApproveLimiter throttles approval issuance globally. Manual UI orders are
// human-speed by nature; 2/sec with burst 5 is generous for the legitimate
// use and stops a runaway client from minting approvals.
var uiApproveLimiter = newUITokenBucket(uiApproveRatePerSec(), uiApproveRateBurst())

// ── Request validation (pure, unit-tested) ──────────────────────────────────

type uiApproveRequest struct {
	Symbol     string  `json:"symbol"`
	Side       string  `json:"side"`
	OrderType  string  `json:"order_type"`
	Quantity   float64 `json:"quantity"`
	LimitPrice float64 `json:"limit_price"`
}

// validateUIApproveRequest enforces the untrusted-input allowlist. Returns the
// normalized (side, orderType) or a machine-readable refusal reason.
func validateUIApproveRequest(req uiApproveRequest, maxNotional float64) (side, orderType string, reason string) {
	if req.Symbol != uiPaperSymbol {
		return "", "", "UI_APPROVE_SYMBOL_NOT_ALLOWED"
	}
	side = strings.ToUpper(strings.TrimSpace(req.Side))
	if side != "BUY" && side != "SELL" {
		return "", "", "UI_APPROVE_BAD_SIDE"
	}
	orderType = strings.ToUpper(strings.TrimSpace(req.OrderType))
	if orderType == "" {
		orderType = "MARKET"
	}
	if orderType != "MARKET" && orderType != "LIMIT" {
		return "", "", "UI_APPROVE_BAD_ORDER_TYPE"
	}
	if math.IsNaN(req.Quantity) || math.IsInf(req.Quantity, 0) || req.Quantity <= 0 {
		return "", "", "UI_APPROVE_BAD_QUANTITY"
	}
	if math.IsNaN(req.LimitPrice) || math.IsInf(req.LimitPrice, 0) || req.LimitPrice <= 0 {
		return "", "", "UI_APPROVE_BAD_LIMIT_PRICE"
	}
	if notional := req.Quantity * req.LimitPrice; notional > maxNotional {
		return "", "", fmt.Sprintf("UI_APPROVE_NOTIONAL_CAP_EXCEEDED_%.0f", maxNotional)
	}
	return side, orderType, ""
}

// ── Handler ─────────────────────────────────────────────────────────────────

func writeUIApproveJSON(w http.ResponseWriter, status int, v map[string]interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// uiApproveHandler issues a signed single-use AEGIS approval for a
// UI-originated paper order. Mounted behind requireControlAuth (operator+) in
// main.go. The returned signal carries its approval at signal["aegis_approval"]
// — the exact envelope VULTURE's verifyApproval expects.
func uiApproveHandler(w http.ResponseWriter, r *http.Request) {
	actor := actorFromContext(r)

	// 1. PAPER/LIVE lock, per request. A UI approval must never exist outside
	// paper mode; the approval VULTURE verifies is mode-bound too.
	if err := modelock.AssertPaper(); err != nil {
		engine.recordControlAudit("ui-approve", actor, true, "refused", "UI_APPROVE_NOT_IN_PAPER_MODE")
		writeUIApproveJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
			"approved": false, "reason": "UI_APPROVE_NOT_IN_PAPER_MODE",
		})
		return
	}

	// 2. Untrusted-input throttle.
	if !uiApproveLimiter.allow() {
		engine.recordControlAudit("ui-approve", actor, true, "refused", "UI_APPROVE_RATE_LIMITED")
		writeUIApproveJSON(w, http.StatusTooManyRequests, map[string]interface{}{
			"approved": false, "reason": "UI_APPROVE_RATE_LIMITED",
		})
		return
	}

	// 3. Strict input validation.
	var req uiApproveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		engine.recordControlAudit("ui-approve", actor, true, "refused", "UI_APPROVE_BAD_REQUEST")
		writeUIApproveJSON(w, http.StatusBadRequest, map[string]interface{}{
			"approved": false, "reason": "UI_APPROVE_BAD_REQUEST",
		})
		return
	}
	side, orderType, vreason := validateUIApproveRequest(req, uiApproveMaxNotionalUSD())
	if vreason != "" {
		engine.recordControlAudit("ui-approve", actor, true, "refused", vreason)
		writeUIApproveJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{
			"approved": false, "reason": vreason,
		})
		return
	}

	// 4. Build the signal. Origin, strategy, symbol and mode are FORCED
	// server-side — never taken from the caller — so a UI request cannot
	// masquerade as an agent signal or a live-mode order.
	signal := map[string]interface{}{
		"signal_id":   uuid.NewString(),
		"strategy_id": uiPaperStrategyID,
		"symbol":      uiPaperSymbol,
		"side":        side,
		"quantity":    req.Quantity,
		"limit_price": req.LimitPrice,
		"stop":        0.0,
		"order_type":  orderType,
		"mode":        uiPaperMode,
		"origin":      uiPaperOrigin,
		// Gate 13 (minimum confidence): a UI-originated order is an explicit
		// operator instruction — full conviction by construction. The value
		// is forced server-side, not taken from the caller.
		"confidence":    1.0,
		"created_at_ms": time.Now().UnixMilli(),
	}

	// 5. The full 14-gate AEGIS validation — identical to the agent path.
	// Gate 5 (stale market data) fails closed here exactly as it does for
	// agent signals until the book_ts writer lands; the refusal reason is
	// honest, not a silent break.
	approved, greason, adjQty := engine.validate(signal)
	if !approved {
		engine.recordControlAudit("ui-approve", actor, true, "rejected", greason)
		log.Printf("UI_APPROVE REJECT [%s] %s → %s", uiPaperStrategyID, signal["signal_id"], greason)
		writeUIApproveJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{
			"approved": false, "reason": greason,
		})
		return
	}
	signal["quantity"] = adjQty
	signal["risk_approved"] = true

	// 6. Mint the single-use approval and audit it BEFORE returning
	// (audit-or-no-trade, same as the Kafka path).
	if engine.approvalPriv == nil {
		engine.recordControlAudit("ui-approve", actor, true, "refused", "APPROVAL_SIGNING_UNAVAILABLE")
		writeUIApproveJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
			"approved": false, "reason": "APPROVAL_SIGNING_UNAVAILABLE",
		})
		return
	}
	appr := engine.issueApproval(signal)
	if err := engine.recordApprovalIssued(appr); err != nil {
		engine.recordControlAudit("ui-approve", actor, true, "refused", "TRUTHCORE_APPEND_FAILED")
		log.Printf("UI_APPROVE REJECT [%s] %s → TRUTHCORE_APPEND_FAILED: %v", uiPaperStrategyID, signal["signal_id"], err)
		writeUIApproveJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
			"approved": false, "reason": "TRUTHCORE_APPEND_FAILED",
		})
		return
	}
	signal["aegis_approval"] = appr.ToMap()

	engine.recordControlAudit("ui-approve", actor, true, "approved",
		fmt.Sprintf("signal=%s approval=%s", signal["signal_id"], appr.ApprovalID))
	log.Printf("UI_APPROVE [%s] %s approval=%s", uiPaperStrategyID, signal["signal_id"], appr.ApprovalID[:8])
	writeUIApproveJSON(w, http.StatusOK, map[string]interface{}{
		"approved": true, "signal": signal, "aegis_approval": appr.ToMap(),
	})
}
