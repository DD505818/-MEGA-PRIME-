package main

// Gate 4 broker health — fail-closed (item 5 execution-authority repair).
//
// Failure mode under test: broker:status had no writer and a missing key
// was treated as healthy, so Gate 4 could never fire. A missing,
// unreadable, or unrecognized value must now reject; only an explicit UP
// passes. The writer is market-data-service (UP on a successful Kraken
// poll, DEGRADED after consecutive failures, TTL'd).
//
// Run: go test -run 'TestGate4' -v

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestGate4MissingKeyFailsClosed(t *testing.T) {
	eng, fr := testRiskEngine(t)
	// Remove the UP seed testRiskEngine provides: a missing key must reject.
	if err := fr.Del(context.Background(), "broker:status").Err(); err != nil {
		t.Fatal(err)
	}
	setBookTS(t, fr, "BTCUSDT", fmt.Sprintf("%d", time.Now().UnixMilli()))

	ok, reason, _ := eng.validate(gate5Signal("sig-g4-missing"))
	if ok || reason != "GATE4_BROKER_STATUS_UNKNOWN" {
		t.Fatalf("got ok=%t reason=%q, want GATE4_BROKER_STATUS_UNKNOWN", ok, reason)
	}
}

func TestGate4DownAndDegradedReject(t *testing.T) {
	for _, status := range []string{"DOWN", "DEGRADED"} {
		eng, fr := testRiskEngine(t)
		if err := fr.Set(context.Background(), "broker:status", status, 0).Err(); err != nil {
			t.Fatal(err)
		}
		setBookTS(t, fr, "BTCUSDT", fmt.Sprintf("%d", time.Now().UnixMilli()))

		ok, reason, _ := eng.validate(gate5Signal("sig-g4-" + status))
		if ok || reason != "GATE4_BROKER_DOWN" {
			t.Fatalf("status %q: got ok=%t reason=%q, want GATE4_BROKER_DOWN", status, ok, reason)
		}
	}
}

func TestGate4UnrecognizedValueFailsClosed(t *testing.T) {
	eng, fr := testRiskEngine(t)
	if err := fr.Set(context.Background(), "broker:status", "MAYBE", 0).Err(); err != nil {
		t.Fatal(err)
	}
	setBookTS(t, fr, "BTCUSDT", fmt.Sprintf("%d", time.Now().UnixMilli()))

	ok, reason, _ := eng.validate(gate5Signal("sig-g4-garbage"))
	if ok || reason != "GATE4_BROKER_STATUS_UNKNOWN" {
		t.Fatalf("got ok=%t reason=%q, want GATE4_BROKER_STATUS_UNKNOWN", ok, reason)
	}
}

func TestGate4UpPasses(t *testing.T) {
	eng, fr := testRiskEngine(t)
	setBookTS(t, fr, "BTCUSDT", fmt.Sprintf("%d", time.Now().UnixMilli()))

	ok, reason, _ := eng.validate(gate5Signal("sig-g4-up"))
	if !ok {
		t.Fatalf("UP broker must pass Gate 4, got %q", reason)
	}
}
