package main

// PAPER UI order path — submission endpoint for UI-originated orders.
//
// Doctrine position (Devon's 2026-10-10 own-words amendment, split for safety):
// the UI may REQUEST a paper order; it never executes one. This endpoint is
// the request intake at VULTURE. It accepts a signal envelope that already
// carries a signed, single-use AEGIS approval (minted by risk-service
// POST /approve, which ran the full 14-gate validation) and feeds it to the
// IDENTICAL pipeline Kafka-sourced agent signals travel: processSignal
// re-verifies the approval (signature, expiry, field binding, single-use
// claim), re-checks the kill switch and the durable audit halt, audits the
// order in TruthCore BEFORE routing (audit-or-no-trade), and fills via
// paperFill — simulated against real market data, because Kraken has no
// paper API. liveFill remains a hard error; there is no code path from this
// endpoint to a live venue.
//
// Security properties:
//   - modelock.AssertPaper() on EVERY request: PAPER_MODE=true required,
//     LIVE_TRADING_ENABLED=true vetoes unconditionally, anything else
//     fail-closed. The endpoint cannot exist meaningfully outside paper mode.
//   - The signed approval is the capability: no approval (or a bad, expired,
//     replayed, or field-mismatched one) → refused, exactly as for agent
//     signals. There is no trusted-caller bypass.
//   - Defense in depth on origin: the signal must carry origin "UI_PAPER",
//     strategy_id "UI_PAPER_MANUAL", and symbol "XBTUSD" (program scope:
//     Kraken BTC/USD only). Anything else is refused before processSignal.
//     verifyApproval re-checks the field binding independently.
//   - Synchronous: the order result (FILLED / CANCELLED with an honest
//     cancel_reason) is returned in the response — the UI renders exactly
//     what the engine decided, never a fabrication.
//
// Explicit non-goals: no live path (LIVE stays locked; the LIVE UI path is
// unbuilt pending Devon's explicit informed confirmation + certification),
// no new order types beyond what the approval already binds.

import (
	"encoding/json"
	"net/http"

	"github.com/omega-prime-delta/modelock"
)

// uiPaperOrderEnvelope is the POST /orders/ui body: the signal as issued by
// risk-service POST /approve, carrying its approval at "aegis_approval".
// It is decoded as a generic map because processSignal / verifyApproval
// operate on the same envelope shape as the Kafka consumer path.

const (
	uiOrderSymbol     = "XBTUSD"
	uiOrderStrategyID = "UI_PAPER_MANUAL"
	uiOrderOrigin     = "UI_PAPER"
)

func writeUIOrderJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// uiOrdersHandler serves POST /orders/ui.
func (e *ExecutionEngine) uiOrdersHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeUIOrderJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{
			"error": "method not allowed",
		})
		return
	}

	// PAPER/LIVE lock, per request. Outside paper mode this endpoint does
	// not exist in any meaningful sense.
	if err := modelock.AssertPaper(); err != nil {
		writeUIOrderJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
			"error": "UI_ORDER_NOT_IN_PAPER_MODE",
		})
		return
	}

	var signal map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&signal); err != nil {
		writeUIOrderJSON(w, http.StatusBadRequest, map[string]interface{}{
			"error": "UI_ORDER_BAD_REQUEST",
		})
		return
	}

	// Defense in depth: only UI-paper signals may enter here. The approval
	// binding is re-verified independently inside processSignal.
	if strOf(signal["origin"]) != uiOrderOrigin ||
		strOf(signal["strategy_id"]) != uiOrderStrategyID ||
		strOf(signal["symbol"]) != uiOrderSymbol {
		order := e.refuse(signal, "UI_ORDER_ORIGIN_NOT_ALLOWED")
		writeUIOrderJSON(w, http.StatusUnprocessableEntity, order)
		return
	}

	// The identical pipeline as agent signals — approval re-verification,
	// kill-switch check, audit halt, TruthCore audit, paperFill.
	// Synchronous so the UI can render the engine's actual decision.
	order := e.processSignal(signal)
	writeUIOrderJSON(w, http.StatusOK, order)
}
