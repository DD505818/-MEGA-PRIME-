package main

// Tests for the PAPER UI order path — /approve approval issuance.
//
// Failure modes under test:
//   - non-paper process mode (or LIVE_TRADING_ENABLED) → 503, no approval
//   - untrusted input outside the allowlist → 422 with honest reasons
//   - rate limiter exhaustion → 429
//   - a valid UI order → 200 with a signed, field-bound, single-use approval
//     whose signal carries the forced origin tags (never caller-supplied)

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/omega-prime-delta/approval"
	"github.com/omega-prime-delta/truthclient"
)

func TestValidateUIApproveRequest(t *testing.T) {
	const maxNotional = 5000.0
	valid := uiApproveRequest{Symbol: "XBTUSD", Side: "BUY", OrderType: "MARKET", Quantity: 0.01, LimitPrice: 125000}
	cases := []struct {
		name   string
		mutate func(*uiApproveRequest)
		reason string // "" = valid
	}{
		{"valid market", func(r *uiApproveRequest) {}, ""},
		{"valid limit lowercase side", func(r *uiApproveRequest) { r.Side = "sell"; r.OrderType = "limit" }, ""},
		{"empty order type defaults to MARKET", func(r *uiApproveRequest) { r.OrderType = "" }, ""},
		{"wrong symbol", func(r *uiApproveRequest) { r.Symbol = "BTCUSDT" }, "UI_APPROVE_SYMBOL_NOT_ALLOWED"},
		{"empty symbol", func(r *uiApproveRequest) { r.Symbol = "" }, "UI_APPROVE_SYMBOL_NOT_ALLOWED"},
		{"bad side", func(r *uiApproveRequest) { r.Side = "HOLD" }, "UI_APPROVE_BAD_SIDE"},
		{"bad order type", func(r *uiApproveRequest) { r.OrderType = "STOP" }, "UI_APPROVE_BAD_ORDER_TYPE"},
		{"iceberg rejected", func(r *uiApproveRequest) { r.OrderType = "ICEBERG" }, "UI_APPROVE_BAD_ORDER_TYPE"},
		{"zero qty", func(r *uiApproveRequest) { r.Quantity = 0 }, "UI_APPROVE_BAD_QUANTITY"},
		{"negative qty", func(r *uiApproveRequest) { r.Quantity = -0.5 }, "UI_APPROVE_BAD_QUANTITY"},
		{"NaN qty", func(r *uiApproveRequest) { r.Quantity = math.NaN() }, "UI_APPROVE_BAD_QUANTITY"},
		{"Inf qty", func(r *uiApproveRequest) { r.Quantity = math.Inf(1) }, "UI_APPROVE_BAD_QUANTITY"},
		{"zero price", func(r *uiApproveRequest) { r.LimitPrice = 0 }, "UI_APPROVE_BAD_LIMIT_PRICE"},
		{"negative price", func(r *uiApproveRequest) { r.LimitPrice = -100 }, "UI_APPROVE_BAD_LIMIT_PRICE"},
		{"notional cap exceeded", func(r *uiApproveRequest) { r.Quantity = 1.0 }, "UI_APPROVE_NOTIONAL_CAP_EXCEEDED_5000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := valid
			tc.mutate(&req)
			side, orderType, reason := validateUIApproveRequest(req, maxNotional)
			if reason != tc.reason {
				t.Fatalf("reason = %q, want %q", reason, tc.reason)
			}
			if tc.reason == "" {
				if side != "BUY" && side != "SELL" {
					t.Fatalf("side not normalized: %q", side)
				}
				if orderType != "MARKET" && orderType != "LIMIT" {
					t.Fatalf("orderType not normalized: %q", orderType)
				}
			}
		})
	}
}

func TestUITokenBucket(t *testing.T) {
	b := newUITokenBucket(2, 3)
	// Burst of 3 allowed.
	for i := 0; i < 3; i++ {
		if !b.allow() {
			t.Fatalf("burst token %d denied", i)
		}
	}
	// 4th immediately denied.
	if b.allow() {
		t.Fatal("token granted beyond burst capacity")
	}
	// After 600ms at 2/s, ~1.2 tokens refill → one allowed.
	time.Sleep(600 * time.Millisecond)
	if !b.allow() {
		t.Fatal("no refill after 600ms at 2/s")
	}
}

// withUIApproveEngine installs a test RiskEngine as the package-level engine
// (fresh book_ts for XBTUSD, signing key, fake TruthCore) and restores state.
func withUIApproveEngine(t *testing.T) (*RiskEngine, *fakeRedis) {
	t.Helper()
	t.Setenv("PAPER_MODE", "true")
	t.Setenv("LIVE_TRADING_ENABLED", "")
	eng, fr := testRiskEngine(t)
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.approvalPriv = priv
	ft := &fakeTruthCore{}
	eng.truthClient = truthclient.New(runFakeTruthCore(t, ft), "")
	setBookTS(t, fr, "XBTUSD", strconv.FormatInt(time.Now().UnixMilli(), 10))

	oldEngine := engine
	oldLimiter := uiApproveLimiter
	engine = eng
	uiApproveLimiter = newUITokenBucket(1000, 1000) // effectively unlimited for tests
	t.Cleanup(func() {
		engine = oldEngine
		uiApproveLimiter = oldLimiter
	})
	return eng, fr
}

func postUIApprove(t *testing.T, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/approve", bytes.NewReader(raw))
	rr := httptest.NewRecorder()
	uiApproveHandler(rr, req)
	return rr
}

func decodeUIApprove(t *testing.T, rr *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var out map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("response not JSON: %v", err)
	}
	return out
}

// Non-paper process mode must refuse before any validation or approval.
func TestUIApproveRefusesWhenNotPaper(t *testing.T) {
	withUIApproveEngine(t)
	for _, env := range []struct {
		name, paper, live string
	}{
		{"unset paper mode", "", ""},
		{"paper false", "false", ""},
		{"live flag vetoes", "true", "true"},
	} {
		t.Run(env.name, func(t *testing.T) {
			t.Setenv("PAPER_MODE", env.paper)
			t.Setenv("LIVE_TRADING_ENABLED", env.live)
			rr := postUIApprove(t, map[string]interface{}{
				"symbol": "XBTUSD", "side": "BUY", "order_type": "MARKET",
				"quantity": 0.01, "limit_price": 125000.0,
			})
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", rr.Code)
			}
			if got := decodeUIApprove(t, rr)["reason"]; got != "UI_APPROVE_NOT_IN_PAPER_MODE" {
				t.Fatalf("reason = %v, want UI_APPROVE_NOT_IN_PAPER_MODE", got)
			}
		})
	}
}

// Untrusted input outside the allowlist is refused with honest reasons.
func TestUIApproveRejectsBadInput(t *testing.T) {
	withUIApproveEngine(t)
	cases := []struct {
		name   string
		body   map[string]interface{}
		status int
		reason string
	}{
		{"wrong symbol", map[string]interface{}{"symbol": "ETHUSD", "side": "BUY", "quantity": 0.01, "limit_price": 125000.0}, 422, "UI_APPROVE_SYMBOL_NOT_ALLOWED"},
		{"bad side", map[string]interface{}{"symbol": "XBTUSD", "side": "HOLD", "quantity": 0.01, "limit_price": 125000.0}, 422, "UI_APPROVE_BAD_SIDE"},
		{"stop type", map[string]interface{}{"symbol": "XBTUSD", "side": "BUY", "order_type": "STOP", "quantity": 0.01, "limit_price": 125000.0}, 422, "UI_APPROVE_BAD_ORDER_TYPE"},
		{"zero qty", map[string]interface{}{"symbol": "XBTUSD", "side": "BUY", "quantity": 0.0, "limit_price": 125000.0}, 422, "UI_APPROVE_BAD_QUANTITY"},
		{"notional cap", map[string]interface{}{"symbol": "XBTUSD", "side": "BUY", "quantity": 1.0, "limit_price": 125000.0}, 422, "UI_APPROVE_NOTIONAL_CAP_EXCEEDED_5000"},
		{"malformed json", nil, 400, "UI_APPROVE_BAD_REQUEST"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rr *httptest.ResponseRecorder
			if tc.body == nil {
				req := httptest.NewRequest(http.MethodPost, "/approve", bytes.NewReader([]byte("{bad json")))
				rr = httptest.NewRecorder()
				uiApproveHandler(rr, req)
			} else {
				rr = postUIApprove(t, tc.body)
			}
			if rr.Code != tc.status {
				t.Fatalf("status = %d, want %d", rr.Code, tc.status)
			}
			if got := decodeUIApprove(t, rr)["reason"]; got != tc.reason {
				t.Fatalf("reason = %v, want %v", got, tc.reason)
			}
		})
	}
}

// A valid UI order gets a signed, field-bound, single-use approval, and the
// signal carries the forced origin tags — never caller-supplied values.
func TestUIApproveIssuesBoundApproval(t *testing.T) {
	eng, _ := withUIApproveEngine(t)
	rr := postUIApprove(t, map[string]interface{}{
		// Attempt to smuggle agent identity / live mode / another symbol:
		// all must be overridden server-side.
		"symbol": "XBTUSD", "side": "buy", "order_type": "MARKET",
		"quantity": 0.01, "limit_price": 125000.0,
		"strategy_id": "EVIL_AGENT", "origin": "SPOOF", "mode": "live",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	out := decodeUIApprove(t, rr)
	if out["approved"] != true {
		t.Fatalf("approved = %v, want true (body %s)", out["approved"], rr.Body.String())
	}
	sig, ok := out["signal"].(map[string]interface{})
	if !ok {
		t.Fatal("response missing signal")
	}
	// Forced server-side, never caller-supplied.
	if sig["strategy_id"] != uiPaperStrategyID {
		t.Fatalf("strategy_id = %v, want %s", sig["strategy_id"], uiPaperStrategyID)
	}
	if sig["origin"] != uiPaperOrigin {
		t.Fatalf("origin = %v, want %s", sig["origin"], uiPaperOrigin)
	}
	if sig["mode"] != uiPaperMode {
		t.Fatalf("mode = %v, want %s", sig["mode"], uiPaperMode)
	}
	if sig["symbol"] != uiPaperSymbol {
		t.Fatalf("symbol = %v, want %s", sig["symbol"], uiPaperSymbol)
	}
	if sig["side"] != "BUY" {
		t.Fatalf("side = %v, want BUY (normalized)", sig["side"])
	}
	raw, ok := out["aegis_approval"].(map[string]interface{})
	if !ok {
		t.Fatal("response missing aegis_approval")
	}
	appr, err := approval.FromMap(raw)
	if err != nil {
		t.Fatalf("approval malformed: %v", err)
	}
	// The approval must verify against the engine's public key and bind the
	// signal's execution-critical fields exactly.
	if err := appr.Verify(eng.approvalPriv.Public().(ed25519.PublicKey)); err != nil {
		t.Fatalf("approval signature invalid: %v", err)
	}
	if appr.StrategyID != uiPaperStrategyID || appr.Symbol != uiPaperSymbol ||
		appr.Side != "BUY" || appr.Mode != uiPaperMode {
		t.Fatalf("approval not bound to forced fields: %+v", appr)
	}
	if appr.SignalID != sig["signal_id"] {
		t.Fatal("approval signal_id does not match signal")
	}
	if appr.Quantity != sig["quantity"] || appr.LimitPrice != sig["limit_price"] {
		t.Fatal("approval qty/price do not match signal")
	}
	if appr.GatesVersion != approval.GatesVersion {
		t.Fatalf("gates_version = %q, want %q", appr.GatesVersion, approval.GatesVersion)
	}
}

// Rate limiter exhaustion → 429, no approval.
func TestUIApproveRateLimited(t *testing.T) {
	withUIApproveEngine(t)
	uiApproveLimiter = newUITokenBucket(1, 1)
	body := map[string]interface{}{
		"symbol": "XBTUSD", "side": "BUY", "quantity": 0.01, "limit_price": 125000.0,
	}
	rr1 := postUIApprove(t, body)
	if rr1.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", rr1.Code)
	}
	rr2 := postUIApprove(t, body)
	if rr2.Code != http.StatusTooManyRequests {
		t.Fatalf("second request status = %d, want 429", rr2.Code)
	}
	if got := decodeUIApprove(t, rr2)["reason"]; got != "UI_APPROVE_RATE_LIMITED" {
		t.Fatalf("reason = %v, want UI_APPROVE_RATE_LIMITED", got)
	}
}

// Gate refusal (stale book) surfaces the honest gate reason, no approval.
func TestUIApproveSurfacesGateRefusal(t *testing.T) {
	eng, fr := withUIApproveEngine(t)
	_ = eng
	// Expire the book: Gate 5 must fail closed exactly as for agent signals.
	setBookTS(t, fr, "XBTUSD", strconv.FormatInt(time.Now().Add(-time.Hour).UnixMilli(), 10))
	rr := postUIApprove(t, map[string]interface{}{
		"symbol": "XBTUSD", "side": "BUY", "quantity": 0.01, "limit_price": 125000.0,
	})
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rr.Code)
	}
	out := decodeUIApprove(t, rr)
	if out["approved"] != false {
		t.Fatal("approved must be false on gate refusal")
	}
	if reason, _ := out["reason"].(string); len(reason) < 6 || reason[:6] != "GATE5_" {
		t.Fatalf("reason = %v, want GATE5_* (fail-closed freshness)", out["reason"])
	}
	if _, present := out["aegis_approval"]; present {
		t.Fatal("no approval may be issued on gate refusal")
	}
}
