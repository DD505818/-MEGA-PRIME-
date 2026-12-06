'use client';

import { useState } from 'react';

/**
 * PaperOrderForm — the PAPER UI order path, client side.
 *
 * Doctrine boundary: the UI may REQUEST a paper order; it never executes one.
 * This form collects side / quantity / type / limit price and POSTs to
 * /api/paper-orders, which orchestrates server-side (reference price, AEGIS
 * approval, VULTURE submission). The form renders exactly what the engine
 * decided — FILLED with the simulated fill, or the honest refusal reason —
 * and fabricates nothing.
 *
 * Paper only: XBTUSD (Kraken BTC/USD), MARKET/LIMIT, per-order notional cap
 * enforced server-side. There is no live path.
 */

type SubmitState =
  | { kind: 'idle' }
  | { kind: 'submitting' }
  | { kind: 'done'; ok: boolean; summary: string; detail?: string };

export function PaperOrderForm() {
  const [side, setSide] = useState<'BUY' | 'SELL'>('BUY');
  const [quantity, setQuantity] = useState('0.01');
  const [orderType, setOrderType] = useState<'MARKET' | 'LIMIT'>('MARKET');
  const [limitPrice, setLimitPrice] = useState('');
  const [state, setState] = useState<SubmitState>({ kind: 'idle' });

  async function submit() {
    setState({ kind: 'submitting' });
    try {
      const res = await fetch('/api/paper-orders', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({
          side,
          quantity: Number(quantity),
          orderType,
          ...(orderType === 'LIMIT' ? { limitPrice: Number(limitPrice) } : {}),
        }),
      });
      const body = (await res.json()) as {
        approved?: boolean;
        reason?: string;
        detail?: string;
        referencePrice?: number;
        order?: {
          order_id?: string;
          state?: string;
          side?: string;
          quantity?: number;
          avg_fill_price?: number;
          meta?: { cancel_reason?: string };
        };
      };
      if (res.ok && body.approved && body.order) {
        const o = body.order;
        const filled =
          o.state === 'FILLED'
            ? `FILLED ${o.side} ${o.quantity} XBTUSD @ ${o.avg_fill_price}`
            : `${o.state} — ${o.meta?.cancel_reason ?? 'no reason given'}`;
        setState({
          kind: 'done',
          ok: o.state === 'FILLED',
          summary: filled,
          detail: `order ${o.order_id} · ref ${body.referencePrice}`,
        });
      } else {
        setState({
          kind: 'done',
          ok: false,
          summary: `Refused: ${body.reason ?? `HTTP ${res.status}`}`,
          detail: body.detail,
        });
      }
    } catch (e) {
      setState({
        kind: 'done',
        ok: false,
        summary: 'Request failed: order path unreachable',
        detail: e instanceof Error ? e.message : undefined,
      });
    }
  }

  const input =
    'w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1 text-sm text-zinc-100';

  return (
    <div className="panel space-y-3 text-sm">
      <div className="flex items-center justify-between">
        <h3 className="font-semibold text-zinc-100">Paper order — XBTUSD</h3>
        <span className="rounded bg-amber-900/60 px-2 py-0.5 text-xs text-amber-200">
          PAPER ONLY · simulated fills
        </span>
      </div>

      <div className="flex gap-2">
        {(['BUY', 'SELL'] as const).map((s) => (
          <button
            key={s}
            type="button"
            onClick={() => setSide(s)}
            className={`flex-1 rounded px-3 py-1.5 font-semibold ${
              side === s
                ? s === 'BUY'
                  ? 'bg-emerald-700 text-white'
                  : 'bg-rose-700 text-white'
                : 'bg-zinc-800 text-zinc-400'
            }`}
          >
            {s}
          </button>
        ))}
      </div>

      <label className="block">
        <span className="text-xs text-zinc-400">Quantity (BTC)</span>
        <input
          className={input}
          inputMode="decimal"
          value={quantity}
          onChange={(e) => setQuantity(e.target.value)}
        />
      </label>

      <label className="block">
        <span className="text-xs text-zinc-400">Order type</span>
        <select
          className={input}
          value={orderType}
          onChange={(e) => setOrderType(e.target.value as 'MARKET' | 'LIMIT')}
        >
          <option value="MARKET">MARKET (fills at reference, simulated)</option>
          <option value="LIMIT">LIMIT</option>
        </select>
      </label>

      {orderType === 'LIMIT' && (
        <label className="block">
          <span className="text-xs text-zinc-400">Limit price (USD)</span>
          <input
            className={input}
            inputMode="decimal"
            value={limitPrice}
            onChange={(e) => setLimitPrice(e.target.value)}
          />
        </label>
      )}

      <button
        type="button"
        disabled={state.kind === 'submitting'}
        onClick={submit}
        className="w-full rounded bg-zinc-100 px-3 py-2 font-semibold text-zinc-900 disabled:opacity-50"
      >
        {state.kind === 'submitting' ? 'Requesting…' : 'Request paper order'}
      </button>

      {state.kind === 'done' && (
        <div
          className={`rounded border px-3 py-2 ${
            state.ok ? 'border-emerald-800 bg-emerald-950/40' : 'border-rose-800 bg-rose-950/40'
          }`}
        >
          <div className={state.ok ? 'text-emerald-200' : 'text-rose-200'}>{state.summary}</div>
          {state.detail && <div className="mt-1 text-xs text-zinc-400">{state.detail}</div>}
        </div>
      )}

      <p className="text-xs text-zinc-500">
        Routes through AEGIS approval (14 gates) and TruthCore audit before any
        simulated fill. Refusals show the engine&apos;s reason verbatim.
      </p>
    </div>
  );
}
