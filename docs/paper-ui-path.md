# PAPER UI Order Path — Design & Review Notes

Branch: `feature/paper-ui-order-path` (from `efa769a`).
Status: implementation + tests green locally (Go 1.23.6: risk-service, execution-service
full suites; web-ui: `tsc --noEmit` clean, vitest 9/9). **Not pushed, not merged —
review PR only, merge on Devon's explicit word.**

## 1. What this is

Devon's 2026-10-10 own-words amendment ("Authorize a paper/live trading ui path;"),
split for safety per the standing rule:

- **PAPER UI path — built here.** The UI may *request* a paper order. It never executes one.
- **LIVE UI path — not built.** Unbuilt and locked until Devon explicitly confirms, in
  his own words, that he intends UI-originated live orders without certification and
  without a proven edge.

## 2. Authority flow

```
Browser form            Next.js server route          risk-service              execution-service
(PaperOrderForm)        (/api/paper-orders)           POST /approve             POST /orders/ui
      │                        │                            │                          │
      │  {side,qty,type,px}    │                            │                          │
      ├───────────────────────►│                            │                          │
      │                        │── Kraken ticker (ref px) ─►│ (public API, 5s cache)   │
      │                        │   guardrails: notional cap │                          │
      │                        │   LIMIT ±2% collar         │                          │
      │                        │                            │                          │
      │                        │  operator JWT (aud         │                          │
      │                        │  "risk-service")           │                          │
      │                        ├───────────────────────────►│                          │
      │                        │                            │ modelock.AssertPaper()   │
      │                        │                            │ rate limit 2/s           │
      │                        │                            │ allowlist validation     │
      │                        │                            │ 14-gate validate()       │
      │                        │                            │ issueApproval (Ed25519,  │
      │                        │                            │  single-use, 60s TTL)    │
      │                        │                            │ TruthCore append         │
      │                        │◄── {signal, aegis_approval}│                          │
      │                        │                                               │
      │                        │  signal VERBATIM (numbers untouched —         │
      │                        │  the approval binds them exactly)              │
      │                        ├──────────────────────────────────────────────►│
      │                        │                            │ modelock.AssertPaper()   │
      │                        │                            │ origin allowlist        │
      │                        │                            │ processSignal: approval │
      │                        │                            │  re-verify, kill check, │
      │                        │                            │  audit halt, TruthCore, │
      │                        │                            │  paperFill (simulated)  │
      │                        │◄───────────────────────────│ {order: FILLED/...}     │
      │◄── order decision ─────│                                               │
```

Every authority decision happens server-side. The browser sees only the form and
the engine's actual decision. Backend URLs and the operator token never reach
the browser.

## 3. Why this shape (no parallel path)

- **Same chain as agent signals.** `POST /approve` calls the identical
  `validate()` (14 gates), `issueApproval()`, `recordApprovalIssued()` as the
  Kafka consumer path. `POST /orders/ui` calls the identical `processSignal()`
  the Kafka consumer calls. There is no weaker, faster, or bypass route.
- **The approval is the capability.** VULTURE re-verifies signature, expiry,
  field binding, and single-use claim independently — trust in the caller is
  not required and not granted.
- **Modelock per request, both services.** `PAPER_MODE=true` required,
  `LIVE_TRADING_ENABLED=true` vetoes unconditionally, anything else fail-closed.
  A UI approval cannot authorize live execution: VULTURE verifies under the
  same lock, and `liveFill` is a hard error.
- **UI as untrusted input.** Strict allowlist (XBTUSD only, BUY/SELL,
  MARKET/LIMIT, finite positive qty/price), per-order notional cap ($5k
  default), LIMIT collar ±2% around the server-fetched reference price,
  token-bucket throttle (2/s, burst 5). Origin tags (`UI_PAPER_MANUAL` /
  `UI_PAPER`) are forced server-side, never caller-supplied, for isolated P&L.
- **Fills simulated against real market data.** Kraken has no paper API.
  MARKET orders are marketable at the server-fetched Kraken XBTUSD reference
  price; `paperFill` applies the existing impact+jitter model.

## 4. Known behaviors (not bugs)

- **Gate 5 has no `book_ts` writer yet** (docs/phase-1b-review.md "Undone").
  Until the market-data pipeline writes `book_ts:XBTUSD`, UI orders are refused
  at Gate 5 with `GATE5_NO_BOOK_TS` — exactly like agent signals. Fail-closed
  is the designed behavior; the refusal reason is honest, surfaced verbatim in
  the form. The UI path lights up fully when the writer lands. (Verified in
  `TestUIApproveSurfacesGateRefusal`.)
- **Operator token TTL ≤ 24h** (docs/operator-token-policy.md). The Next.js
  route needs `RISK_SERVICE_OPERATOR_TOKEN` (aud `risk-service`, role
  operator), minted per session via `scripts/mint_operator_token.py`. Expiry
  surfaces as honest `401 OPERATOR_SESSION_EXPIRED` with the mint command —
  never a silent failure.
- **Venue quirk (pre-existing, unchanged):** `selectVenue("XBTUSD")` falls
  through to `"Alpaca"` — the same mapping agent signals get. Out of scope for
  this PR; flagged, not fixed.

## 5. Threat model

| Threat | Mitigation |
|---|---|
| Attacker reaches `POST /orders/ui` directly | Approval required; none mints without operator JWT on risk-service. Direct calls without a valid approval → `APPROVAL_MISSING`. |
| Attacker replays an approval | Single-use claim (`SET NX`) → `APPROVAL_REPLAY`. Tested. |
| Attacker tampers with fields post-approval | Exact field binding → `APPROVAL_FIELD_MISMATCH`. Tested at VULTURE. |
| Attacker spams approvals | Token bucket 2/s burst 5 → `429`. Tested. |
| Fat-finger $1M order | Notional cap ($5k) + LIMIT collar (±2%) → `422`. Tested both layers. |
| Mode confusion → live execution | `AssertPaper` per request on both services; approval is mode-bound; `liveFill` is a hard error. Tested (unset/false/LIVE flag). |
| UI claims to be an agent | Origin/strategy/symbol forced server-side; `/orders/ui` allowlists them. Tested. |
| Lost audit | Approval and order are TruthCore-appended before return/routing; append failure refuses. Tested via fake chain. |

## 6. Files changed

- `apps/risk-service/ui_approve.go` — `POST /approve` (operator-authed in main.go).
- `apps/risk-service/ui_approve_test.go` — 20 cases incl. full issuance path.
- `apps/execution-service/ui_orders.go` — `POST /orders/ui`.
- `apps/execution-service/ui_orders_test.go` — 10 cases incl. end-to-end fill.
- `apps/execution-service/main.go` — `processSignal`/`refuse` now return `*Order`
  (Kafka caller unchanged: `go e.processSignal(signal)`); route registered.
- `apps/risk-service/main.go` — `/approve` registered behind `requireControlAuth`
  (operator+), same as `/kill`.
- `apps/web-ui/src/app/api/paper-orders/route.ts` — server orchestration.
- `apps/web-ui/src/app/api/paper-orders/route.test.ts` — 9 vitest cases.
- `apps/web-ui/src/components/execution/PaperOrderForm.tsx` — order form.
- `apps/web-ui/src/app/(dashboard)/execution/page.tsx` — form mounted.
- `docker-compose.yml`, `.env.example` — `RISK_SERVICE_OPERATOR_TOKEN`,
  `PAPER_UI_*` knobs with safe defaults.

## 7. Test report (this environment, Go 1.23.6 installed locally for this PR)

- `apps/risk-service`: `go build`, `go vet`, `go test ./...` — **ok** (full suite).
- `apps/execution-service`: `go build`, `go vet`, `go test ./...` — **ok** (full suite).
- `apps/web-ui`: `tsc --noEmit` clean; `vitest run` 9/9 on the new route.
- Not run here: `docker compose` end-to-end (no Docker in this environment),
  Rust market-data-service (untouched), Playwright e2e. CI should cover.

## 8. Operator runbook (post-merge)

1. `export RISK_SERVICE_OPERATOR_TOKEN=$(scripts/mint_operator_token.py --aud risk-service --role operator --hours 8)` — re-mint per session (≤24h).
2. `docker compose up` — place a MARKET order from Execution → Paper order form.
3. Expect `FILLED` with simulated fill, or the honest gate reason (today:
   `GATE5_NO_BOOK_TS` until the book writer lands).
4. TruthCore: every approval and fill is in the hash chain; UI orders carry
   `strategy_id UI_PAPER_MANUAL` / `origin UI_PAPER` for isolated attribution.

## 9. Explicit non-goals

No live path. No new agents. No order types beyond MARKET/LIMIT. No changes to
the 14 gates, the approval cryptography, the modelock, or TruthCore. No
weakening of any existing boundary.
