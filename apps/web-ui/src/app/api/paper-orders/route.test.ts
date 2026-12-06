import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { POST, __resetPriceCacheForTests } from './route';

const TICKER_URL = 'https://api.kraken.com/0/public/Ticker?pair=XBTUSD';

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

function tickerOk(price = '125000.0') {
  return jsonResponse({ result: { XXBTZUSD: { c: [price] } } });
}

const APPROVAL_SIGNAL = {
  signal_id: 'sig-1',
  strategy_id: 'UI_PAPER_MANUAL',
  symbol: 'XBTUSD',
  side: 'BUY',
  quantity: 0.01,
  limit_price: 125000,
  mode: 'paper',
  origin: 'UI_PAPER',
  aegis_approval: { approval_id: 'appr-1' },
};

describe('POST /api/paper-orders', () => {
  const realFetch = globalThis.fetch;
  let calls: { url: string; init?: RequestInit }[];

  function mockFetch(handler: (url: string, init?: RequestInit) => Response | Promise<Response>) {
    calls = [];
    vi.stubGlobal('fetch', async (url: string, init?: RequestInit) => {
      calls.push({ url, init });
      return handler(url, init);
    });
  }

  function validOrder() {
    return new Request('http://localhost/api/paper-orders', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ side: 'BUY', quantity: 0.01, orderType: 'MARKET' }),
    });
  }

  beforeEach(() => {
    process.env.RISK_SERVICE_URL = 'http://risk:8080';
    process.env.EXECUTION_SERVICE_URL = 'http://exec:8081';
    process.env.RISK_SERVICE_OPERATOR_TOKEN = 'tok';
    delete process.env.PAPER_UI_MAX_NOTIONAL_USD;
    delete process.env.PAPER_UI_LIMIT_COLLAR_BPS;
    __resetPriceCacheForTests();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    globalThis.fetch = realFetch;
    delete process.env.RISK_SERVICE_URL;
    delete process.env.EXECUTION_SERVICE_URL;
    delete process.env.RISK_SERVICE_OPERATOR_TOKEN;
  });

  it('returns 503 when the path is not configured', async () => {
    delete process.env.RISK_SERVICE_OPERATOR_TOKEN;
    const res = await POST(validOrder());
    expect(res.status).toBe(503);
    const body = (await res.json()) as { reason: string };
    expect(body.reason).toContain('RISK_SERVICE_OPERATOR_TOKEN');
  });

  it('returns 400 on bad form input', async () => {
    const res = await POST(
      new Request('http://localhost/api/paper-orders', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ side: 'HOLD', quantity: -1 }),
      }),
    );
    expect(res.status).toBe(400);
  });

  it('returns 503 when the reference price is unavailable', async () => {
    mockFetch((url) => {
      if (url === TICKER_URL) throw new Error('boom');
      return jsonResponse({});
    });
    const res = await POST(validOrder());
    expect(res.status).toBe(503);
    const body = (await res.json()) as { reason: string };
    expect(body.reason).toContain('reference price unavailable');
  });

  it('refuses orders over the notional cap', async () => {
    mockFetch((url) => (url === TICKER_URL ? tickerOk() : jsonResponse({})));
    const res = await POST(
      new Request('http://localhost/api/paper-orders', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ side: 'BUY', quantity: 1, orderType: 'MARKET' }),
      }),
    );
    expect(res.status).toBe(422);
    const body = (await res.json()) as { reason: string };
    expect(body.reason).toContain('UI_ORDER_NOTIONAL_CAP_EXCEEDED');
    // Risk must never have been called.
    expect(calls.some((c) => c.url.includes('/approve'))).toBe(false);
  });

  it('refuses LIMIT orders outside the collar', async () => {
    mockFetch((url) => (url === TICKER_URL ? tickerOk('100000.0') : jsonResponse({})));
    const res = await POST(
      new Request('http://localhost/api/paper-orders', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({
          side: 'BUY',
          quantity: 0.01,
          orderType: 'LIMIT',
          limitPrice: 50000,
        }),
      }),
    );
    expect(res.status).toBe(422);
    const body = (await res.json()) as { reason: string; deviationBps: number };
    expect(body.reason).toBe('UI_ORDER_LIMIT_PRICE_OUTSIDE_COLLAR');
    expect(body.deviationBps).toBeGreaterThan(200);
  });

  it('maps a rejected operator token to an honest 401', async () => {
    mockFetch((url) => {
      if (url === TICKER_URL) return tickerOk();
      return jsonResponse({ error: 'unauthorized' }, 401);
    });
    const res = await POST(validOrder());
    expect(res.status).toBe(401);
    const body = (await res.json()) as { reason: string; detail: string };
    expect(body.reason).toBe('OPERATOR_SESSION_EXPIRED');
    expect(body.detail).toContain('mint_operator_token.py');
  });

  it('forwards gate refusals honestly', async () => {
    mockFetch((url) => {
      if (url === TICKER_URL) return tickerOk();
      if (url.endsWith('/approve'))
        return jsonResponse({ approved: false, reason: 'GATE5_NO_BOOK_TS' }, 422);
      return jsonResponse({});
    });
    const res = await POST(validOrder());
    expect(res.status).toBe(422);
    const body = (await res.json()) as { reason: string };
    expect(body.reason).toBe('GATE5_NO_BOOK_TS');
    expect(calls.some((c) => c.url.includes('/orders/ui'))).toBe(false);
  });

  it('orchestrates approve -> submit and returns the engine order verbatim', async () => {
    let submitted: Record<string, unknown> | null = null;
    mockFetch((url, init) => {
      if (url === TICKER_URL) return tickerOk('125000.0');
      if (url.endsWith('/approve')) {
        // The approval request must carry the operator token, not the browser.
        expect(init?.headers).toMatchObject({
          authorization: 'Bearer tok',
        });
        const reqBody = JSON.parse(init?.body as string) as Record<string, unknown>;
        expect(reqBody.symbol).toBe('XBTUSD');
        expect(reqBody.limit_price).toBe(125000); // marketable at reference
        return jsonResponse({ approved: true, signal: APPROVAL_SIGNAL });
      }
      if (url.endsWith('/orders/ui')) {
        submitted = JSON.parse(init?.body as string) as Record<string, unknown>;
        return jsonResponse({ order_id: 'ord-1', state: 'FILLED', avg_fill_price: 125001.5 });
      }
      throw new Error(`unexpected url ${url}`);
    });
    const res = await POST(validOrder());
    expect(res.status).toBe(200);
    const body = (await res.json()) as {
      approved: boolean;
      order: { state: string };
      referencePrice: number;
    };
    expect(body.approved).toBe(true);
    expect(body.order.state).toBe('FILLED');
    expect(body.referencePrice).toBe(125000);
    // The signal reached execution verbatim — numbers untouched so the
    // approval binding holds.
    expect(submitted).toEqual(APPROVAL_SIGNAL);
  });

  it('uses the user limit price for LIMIT orders inside the collar', async () => {
    const captured: { body: Record<string, unknown> | null } = { body: null };
    mockFetch((url, init) => {
      if (url === TICKER_URL) return tickerOk('100000.0');
      if (url.endsWith('/approve')) {
        captured.body = JSON.parse(init?.body as string) as Record<string, unknown>;
        return jsonResponse({ approved: true, signal: APPROVAL_SIGNAL });
      }
      return jsonResponse({ order_id: 'ord-2', state: 'FILLED' });
    });
    const res = await POST(
      new Request('http://localhost/api/paper-orders', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({
          side: 'SELL',
          quantity: 0.02,
          orderType: 'LIMIT',
          limitPrice: 101000, // +1% — inside the ±2% collar
        }),
      }),
    );
    expect(res.status).toBe(200);
    expect(captured.body?.limit_price).toBe(101000);
    expect(captured.body?.side).toBe('SELL');
  });
});
