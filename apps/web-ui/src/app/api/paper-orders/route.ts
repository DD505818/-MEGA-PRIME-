import { NextResponse } from 'next/server';
import { z } from 'zod';

export const dynamic = 'force-dynamic';

/**
 * POST /api/paper-orders — PAPER UI order path (server-side orchestration).
 *
 * Doctrine position (Devon's 2026-10-10 own-words amendment, split for safety):
 * the UI may REQUEST a paper order; it never executes one. This route is the
 * request path. It runs entirely server-side so backend URLs and the operator
 * token never reach the browser.
 *
 * Flow:
 *   1. Validate the form input (zod) — the browser is untrusted input.
 *   2. Fetch the Kraken XBTUSD reference price server-side (5s cache).
 *      Fills are simulated against real market data; Kraken has no paper API,
 *      so the reference price is the honest fill basis.
 *   3. UI guardrails (fat-finger): per-order notional cap
 *      (PAPER_UI_MAX_NOTIONAL_USD, default 5000) and, for LIMIT orders, a
 *      collar around the reference price (PAPER_UI_LIMIT_COLLAR_BPS, default
 *      200 = ±2%). Refusals are honest 422s with machine-readable reasons.
 *   4. POST risk-service /approve (operator JWT, aud "risk-service") with the
 *      order fields. Risk runs the full 14-gate AEGIS validation and returns
 *      a signed single-use approval bound to the exact fields.
 *   5. POST execution-service /orders/ui with the signal VERBATIM (numbers
 *      untouched — the approval binds them exactly) and return the engine's
 *      actual order decision (FILLED / CANCELLED + cancel_reason).
 *
 * Every refusal reason from risk or execution is forwarded honestly; nothing
 * is fabricated. 401 from risk-service means the operator token expired —
 * the UI must tell the operator to mint a fresh one
 * (scripts/mint_operator_token.py --aud risk-service --role operator).
 * There is no live path here: both backends enforce the modelock per request.
 */

const BodySchema = z.object({
  side: z.enum(['BUY', 'SELL']),
  quantity: z.number().positive().finite(),
  orderType: z.enum(['MARKET', 'LIMIT']).default('MARKET'),
  limitPrice: z.number().positive().finite().optional(),
});

const KRAKEN_TICKER_URL = 'https://api.kraken.com/0/public/Ticker?pair=XBTUSD';
const PRICE_CACHE_MS = 5_000;

let priceCache: { price: number; at: number } | null = null;

export function __resetPriceCacheForTests() {
  priceCache = null;
}

async function referencePrice(): Promise<number | null> {
  const now = Date.now();
  if (priceCache && now - priceCache.at < PRICE_CACHE_MS) return priceCache.price;
  try {
    const res = await fetch(KRAKEN_TICKER_URL, { cache: 'no-store' });
    if (!res.ok) return null;
    const body = (await res.json()) as {
      result?: { XXBTZUSD?: { c?: [string] } };
    };
    const px = Number(body?.result?.XXBTZUSD?.c?.[0]);
    if (!Number.isFinite(px) || px <= 0) return null;
    priceCache = { price: px, at: now };
    return px;
  } catch {
    return null;
  }
}

function env(name: string): string | undefined {
  const v = process.env[name];
  return v && v.trim() !== '' ? v : undefined;
}

function unavailable(reason: string) {
  return NextResponse.json({ status: 'Unavailable', reason }, { status: 503 });
}

export async function POST(req: Request) {
  const riskUrl = env('RISK_SERVICE_URL');
  const execUrl = env('EXECUTION_SERVICE_URL');
  const operatorToken = env('RISK_SERVICE_OPERATOR_TOKEN');
  if (!riskUrl || !execUrl || !operatorToken) {
    const missing = [
      !riskUrl && 'RISK_SERVICE_URL',
      !execUrl && 'EXECUTION_SERVICE_URL',
      !operatorToken && 'RISK_SERVICE_OPERATOR_TOKEN',
    ]
      .filter(Boolean)
      .join(', ');
    return unavailable(`paper order path not configured (missing: ${missing})`);
  }

  let body: z.infer<typeof BodySchema>;
  try {
    body = BodySchema.parse(await req.json());
  } catch {
    return NextResponse.json(
      { approved: false, reason: 'UI_ORDER_BAD_FORM_INPUT' },
      { status: 400 },
    );
  }
  if (body.orderType === 'LIMIT' && body.limitPrice === undefined) {
    return NextResponse.json(
      { approved: false, reason: 'UI_ORDER_LIMIT_PRICE_REQUIRED' },
      { status: 400 },
    );
  }

  const ref = await referencePrice();
  if (ref === null) {
    return unavailable('reference price unavailable (Kraken ticker unreachable)');
  }

  const limitPrice = body.orderType === 'LIMIT' ? body.limitPrice! : ref;

  // Fat-finger guardrails (server-side, not bypassable from the browser).
  const maxNotional = Number(env('PAPER_UI_MAX_NOTIONAL_USD') ?? '5000');
  const notional = body.quantity * limitPrice;
  if (Number.isFinite(maxNotional) && maxNotional > 0 && notional > maxNotional) {
    return NextResponse.json(
      { approved: false, reason: `UI_ORDER_NOTIONAL_CAP_EXCEEDED_${maxNotional}` },
      { status: 422 },
    );
  }
  if (body.orderType === 'LIMIT') {
    const collarBps = Number(env('PAPER_UI_LIMIT_COLLAR_BPS') ?? '200');
    const deviationBps = (Math.abs(limitPrice - ref) / ref) * 10_000;
    if (Number.isFinite(collarBps) && collarBps > 0 && deviationBps > collarBps) {
      return NextResponse.json(
        {
          approved: false,
          reason: 'UI_ORDER_LIMIT_PRICE_OUTSIDE_COLLAR',
          referencePrice: ref,
          deviationBps: Math.round(deviationBps * 10) / 10,
        },
        { status: 422 },
      );
    }
  }

  // 1. AEGIS approval (full 14-gate validation, signed single-use approval).
  let approvalRes: Response;
  try {
    approvalRes = await fetch(`${riskUrl}/approve`, {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        authorization: `Bearer ${operatorToken}`,
      },
      body: JSON.stringify({
        symbol: 'XBTUSD',
        side: body.side,
        order_type: body.orderType,
        quantity: body.quantity,
        limit_price: limitPrice,
      }),
      cache: 'no-store',
    });
  } catch {
    return unavailable('risk-service unreachable');
  }
  if (approvalRes.status === 401 || approvalRes.status === 403) {
    return NextResponse.json(
      {
        approved: false,
        reason: 'OPERATOR_SESSION_EXPIRED',
        detail:
          'The operator token was rejected. Mint a fresh one: scripts/mint_operator_token.py --aud risk-service --role operator',
      },
      { status: 401 },
    );
  }
  let approvalBody: {
    approved?: boolean;
    reason?: string;
    signal?: Record<string, unknown>;
  };
  try {
    approvalBody = (await approvalRes.json()) as typeof approvalBody;
  } catch {
    return unavailable('risk-service returned a non-JSON response');
  }
  if (!approvalRes.ok || approvalBody.approved !== true || !approvalBody.signal) {
    return NextResponse.json(
      {
        approved: false,
        reason: approvalBody.reason ?? `RISK_SERVICE_HTTP_${approvalRes.status}`,
      },
      { status: approvalRes.status === 429 ? 429 : 422 },
    );
  }

  // 2. VULTURE submission — the signal goes through VERBATIM. The approval
  // binds every execution-critical field exactly; touching a number here
  // would break the binding and the order would be refused.
  let execRes: Response;
  try {
    execRes = await fetch(`${execUrl}/orders/ui`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify(approvalBody.signal),
      cache: 'no-store',
    });
  } catch {
    return unavailable('execution-service unreachable');
  }
  let order: unknown;
  try {
    order = await execRes.json();
  } catch {
    return unavailable('execution-service returned a non-JSON response');
  }
  return NextResponse.json(
    { approved: true, order, referencePrice: ref },
    { status: execRes.status },
  );
}
