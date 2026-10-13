package main

// Tests for POST /orders/ui — the PAPER UI order submission endpoint.
//
// Failure modes under test:
//   - non-paper process mode (or LIVE_TRADING_ENABLED) → 503, nothing submitted
//   - a signal without the forced UI-paper origin tags → 422 + audited refusal
//   - missing / bad / replayed approval → refused exactly as agent signals are
//   - a valid UI signal → 200 with the FILLED paper order, TruthCore-audited,
//     approval single-use claimed

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omega-prime-delta/approval"
	"github.com/omega-prime-delta/truthclient"
)

// uiSignedSignal builds a UI-paper signal envelope exactly as risk-service
// POST /approve issues it: forced origin tags + signed single-use approval.
func uiSignedSignal(priv ed25519.PrivateKey, signalID, approvalID string) map[string]interface{} {
	a := &approval.Approval{
		ApprovalID: approvalID,
		SignalID:   signalID,
		StrategyID: "UI_PAPER_MANUAL",
		Symbol:     "XBTUSD",
		Side:       "BUY",
		Quantity:   0.01,
		LimitPrice: 125000,
		StopPrice:  0,
		Mode:       "paper",
	}
	a.Sign(priv, time.Now())
	return map[string]interface{}{
		"signal_id":      a.SignalID,
		"strategy_id":    a.StrategyID,
		"symbol":         a.Symbol,
		"side":           a.Side,
		"quantity":       a.Quantity,
		"limit_price":    a.LimitPrice,
		"stop":           a.StopPrice,
		"mode":           a.Mode,
		"origin":         "UI_PAPER",
		"aegis_approval": a.ToMap(),
	}
}

// uiTestEngine is testRig plus a fake TruthCore so the audit-or-no-trade
// path can succeed.
func uiTestEngine(t *testing.T) (*ExecutionEngine, ed25519.PrivateKey, *flakyTruthCore) {
	t.Helper()
	e, priv, _ := testRig(t)
	f := &flakyTruthCore{}
	e.truthClient = truthclient.New(f.run(t), "")
	return e, priv, f
}

func postUIOrder(t *testing.T, e *ExecutionEngine, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/orders/ui", bytes.NewReader(raw))
	rr := httptest.NewRecorder()
	e.uiOrdersHandler(rr, req)
	return rr
}

func decodeUIOrder(t *testing.T, rr *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var out map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("response not JSON: %v\nbody: %s", err, rr.Body.String())
	}
	return out
}

// Outside paper mode the endpoint refuses before touching the signal.
func TestUIOrdersRefusesWhenNotPaper(t *testing.T) {
	e, priv, _ := uiTestEngine(t)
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
			rr := postUIOrder(t, e, uiSignedSignal(priv, "sig-np-1", "appr-np-1"))
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", rr.Code)
			}
			if got := decodeUIOrder(t, rr)["error"]; got != "UI_ORDER_NOT_IN_PAPER_MODE" {
				t.Fatalf("error = %v, want UI_ORDER_NOT_IN_PAPER_MODE", got)
			}
			if len(e.orders) != 0 {
				t.Fatal("no order may be recorded outside paper mode")
			}
		})
	}
}

// Only UI-paper signals may enter: wrong origin/strategy/symbol → refused.
func TestUIOrdersRejectsWrongOrigin(t *testing.T) {
	e, priv, _ := uiTestEngine(t)
	mutate := []struct {
		name string
		f    func(m map[string]interface{})
	}{
		{"agent strategy", func(m map[string]interface{}) { m["strategy_id"] = "AGENT_X" }},
		{"missing origin", func(m map[string]interface{}) { delete(m, "origin") }},
		{"wrong symbol", func(m map[string]interface{}) { m["symbol"] = "ETHUSD" }},
	}
	for _, tc := range mutate {
		t.Run(tc.name, func(t *testing.T) {
			sig := uiSignedSignal(priv, "sig-or-1", "appr-or-1")
			tc.f(sig)
			rr := postUIOrder(t, e, sig)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422", rr.Code)
			}
			out := decodeUIOrder(t, rr)
			if out["state"] != string(StateCancelled) {
				t.Fatalf("state = %v, want CANCELLED", out["state"])
			}
			meta, _ := out["meta"].(map[string]interface{})
			if meta["cancel_reason"] != "UI_ORDER_ORIGIN_NOT_ALLOWED" {
				t.Fatalf("cancel_reason = %v, want UI_ORDER_ORIGIN_NOT_ALLOWED", meta["cancel_reason"])
			}
		})
	}
}

// A UI signal without an approval is refused exactly like an agent signal.
func TestUIOrdersRejectsMissingApproval(t *testing.T) {
	e, priv, _ := uiTestEngine(t)
	sig := uiSignedSignal(priv, "sig-ma-1", "appr-ma-1")
	delete(sig, "aegis_approval")
	rr := postUIOrder(t, e, sig)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with refused order", rr.Code)
	}
	out := decodeUIOrder(t, rr)
	if out["state"] != string(StateCancelled) {
		t.Fatalf("state = %v, want CANCELLED", out["state"])
	}
	meta, _ := out["meta"].(map[string]interface{})
	if meta["cancel_reason"] != "APPROVAL_MISSING" {
		t.Fatalf("cancel_reason = %v, want APPROVAL_MISSING", meta["cancel_reason"])
	}
}

// The happy path: approval verified, kill switch clear, TruthCore audited,
// paperFill simulated — the UI gets the engine's actual decision.
func TestUIOrdersFillsValidPaperOrder(t *testing.T) {
	e, priv, f := uiTestEngine(t)
	rr := postUIOrder(t, e, uiSignedSignal(priv, "sig-ok-1", "appr-ok-1"))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	out := decodeUIOrder(t, rr)
	if out["state"] != string(StateFilled) {
		t.Fatalf("state = %v, want FILLED (body %s)", out["state"], rr.Body.String())
	}
	if out["symbol"] != "XBTUSD" || out["strategy_id"] != "UI_PAPER_MANUAL" {
		t.Fatalf("order lost origin tags: %v / %v", out["symbol"], out["strategy_id"])
	}
	if avg, _ := out["avg_fill_price"].(float64); avg <= 0 {
		t.Fatalf("avg_fill_price = %v, want > 0", out["avg_fill_price"])
	}
	meta, _ := out["meta"].(map[string]interface{})
	if meta["approval_id"] != "appr-ok-1" {
		t.Fatalf("approval_id = %v, want appr-ok-1", meta["approval_id"])
	}
	// TruthCore saw the submission and the fill, in order.
	types := []string{}
	for _, ev := range f.snapshot() {
		types = append(types, ev.EventType)
	}
	if len(types) != 2 || types[0] != truthclient.EventOrderSubmitted || types[1] != truthclient.EventFill {
		t.Fatalf("truth events = %v, want [order_submitted fill]", types)
	}
}

// Replaying the same approval is refused — single-use holds on the UI path.
func TestUIOrdersRejectsReplay(t *testing.T) {
	e, priv, _ := uiTestEngine(t)
	sig := uiSignedSignal(priv, "sig-rp-1", "appr-rp-1")
	rr1 := postUIOrder(t, e, sig)
	if decodeUIOrder(t, rr1)["state"] != string(StateFilled) {
		t.Fatalf("first submission not filled: %s", rr1.Body.String())
	}
	rr2 := postUIOrder(t, e, sig)
	out := decodeUIOrder(t, rr2)
	if out["state"] != string(StateCancelled) {
		t.Fatalf("replay state = %v, want CANCELLED", out["state"])
	}
	meta, _ := out["meta"].(map[string]interface{})
	if meta["cancel_reason"] != "APPROVAL_REPLAY" {
		t.Fatalf("cancel_reason = %v, want APPROVAL_REPLAY", meta["cancel_reason"])
	}
}

// GET is not allowed on the submission endpoint.
func TestUIOrdersRejectsGet(t *testing.T) {
	e, _, _ := uiTestEngine(t)
	req := httptest.NewRequest(http.MethodGet, "/orders/ui", nil)
	rr := httptest.NewRecorder()
	e.uiOrdersHandler(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rr.Code)
	}
}
