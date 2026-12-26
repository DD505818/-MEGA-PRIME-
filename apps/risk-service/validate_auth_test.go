package main

// /validate authentication — item 5 execution-authority repair.
//
// Failure mode under test: /validate is stateful (Gate 11 dedup claim,
// Gate 6 circuit-breaker trip, Gate 7 kill-switch engagement), so an
// unauthenticated caller could burn dedup keys or trip the breaker/kill
// switch. It must sit behind the same operator auth as /kill.
//
// Run: go test -run 'TestValidateAuth' -v

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func validateBody(id string) string {
	return fmt.Sprintf(`{"signal_id":%q,"strategy_id":"test-strategy","symbol":"BTCUSDT","mode":"paper","limit_price":63000,"quantity":0.01,"stop":62000,"confidence":0.9}`,
		id)
}

// No token → 401, and no state may change: the signal's dedup key must
// not be burned by the denied attempt.
func TestValidateAuth_UnauthorizedBurnsNothing(t *testing.T) {
	eng, fr := testRiskEngine(t)
	setBookTS(t, fr, "BTCUSDT", fmt.Sprintf("%d", time.Now().UnixMilli()))
	mux, _ := controlMux(t, eng)

	rr := doPost(t, mux, "/validate", "", validateBody("sig-auth-1"))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /validate: got %d, want 401", rr.Code)
	}
	if got := fr.Get(context.Background(), "risk:seen_signal:sig-auth-1").Val(); got != "" {
		t.Fatal("denied /validate must not claim the dedup record")
	}
	if eng.killSwitch.Load() || eng.circuitBreak.Load() {
		t.Fatal("denied /validate must not touch kill switch or circuit breaker")
	}
}

// A valid operator token reaches validate() and returns the real verdict.
func TestValidateAuth_AuthorizedValidates(t *testing.T) {
	eng, fr := testRiskEngine(t)
	setBookTS(t, fr, "BTCUSDT", fmt.Sprintf("%d", time.Now().UnixMilli()))
	mux, secret := controlMux(t, eng)
	tok := mint(t, secret, "op1", "operator", time.Hour)

	rr := doPost(t, mux, "/validate", tok, validateBody("sig-auth-2"))
	if rr.Code != http.StatusOK {
		t.Fatalf("authorized /validate: got %d, want 200 (body %s)", rr.Code, rr.Body.String())
	}
	var resp struct {
		Approved bool   `json:"approved"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad /validate response: %v", err)
	}
	if !resp.Approved || resp.Reason != "APPROVED" {
		t.Fatalf("authorized /validate: approved=%v reason=%q, want APPROVED", resp.Approved, resp.Reason)
	}
}
