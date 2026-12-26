// Unit tests for OmegaWebSocket. Run: npm run test:unit (node --test, no deps).
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { createRequire } from 'node:module'
import {
  OmegaWebSocket,
  isPaperStatusEvent,
  type WebSocketLike,
  type OmegaMessage,
} from '../../src/services/ws.ts'

const require = createRequire(import.meta.url)
// The real gateway router, exercised in-process for wire compatibility.
const { TopicRouter } = require('../../../apps/websocket-gateway/topic-router.js')

class FakeSocket implements WebSocketLike {
  readyState = 0
  sent: string[] = []
  onopen: (() => void) | null = null
  onclose: (() => void) | null = null
  onerror: (() => void) | null = null
  onmessage: ((ev: { data: unknown }) => void) | null = null
  url: string
  constructor(url: string) { this.url = url }
  send(data: string) { this.sent.push(data) }
  close() { this.readyState = 3; this.onclose?.() }
  open() { this.readyState = 1; this.onopen?.() }
  receive(obj: unknown) { this.onmessage?.({ data: JSON.stringify(obj) }) }
  sentJson() { return this.sent.map((s) => JSON.parse(s)) }
}

function harness(opts: Record<string, unknown> = {}) {
  const sockets: FakeSocket[] = []
  const timers: { fn: () => void; ms: number }[] = []
  const client = new OmegaWebSocket({
    url: 'ws://gateway.test/ws',
    webSocketFactory: (url: string) => {
      const s = new FakeSocket(url)
      sockets.push(s)
      return s
    },
    setTimeoutFn: (fn: () => void, ms: number) => {
      timers.push({ fn, ms })
      return timers.length as unknown as ReturnType<typeof setTimeout>
    },
    clearTimeoutFn: () => {},
    ...opts,
  })
  return { client, sockets, timers }
}

describe('OmegaWebSocket subscribe / routing', () => {
  it('subscribes to paper by default on open, replays desired topics', () => {
    const { client, sockets } = harness()
    client.subscribeTopic('prices', () => {})
    client.connect()
    sockets[0].open()
    assert.deepEqual(sockets[0].sentJson(), [{ type: 'subscribe', channels: ['prices'] }])

    const bare = harness()
    bare.client.connect()
    bare.sockets[0].open()
    assert.deepEqual(bare.sockets[0].sentJson(), [{ type: 'subscribe', channels: ['paper'] }])
  })

  it('routes events by channel and by direct topic, ignores malformed', () => {
    const { client, sockets } = harness()
    const prices: unknown[] = []
    const paper: unknown[] = []
    const all: OmegaMessage[] = []
    client.subscribeTopic('prices', (e) => prices.push(e.data))
    client.onPaperStatus((s) => paper.push(s))
    client.subscribe((m) => all.push(m))
    client.connect()
    sockets[0].open()
    sockets[0].receive({ type: 'event', topic: 'market.prices', ts: 1, data: { symbol: 'BTC/USD', price: 1 } })
    sockets[0].receive({ type: 'event', topic: 'paper.status', ts: 2, data: { mode: 'PAPER', liveLocked: true, executionAuthority: 'none', ts: 2 } })
    sockets[0].receive({ type: 'event', topic: 'risk.alerts', ts: 3, data: {} })
    sockets[0].onmessage?.({ data: 'not json' })
    assert.deepEqual(prices, [{ symbol: 'BTC/USD', price: 1 }])
    assert.equal(paper.length, 1)
    assert.equal(all.filter((m) => m.type === 'event').length, 3)
    assert.equal(isPaperStatusEvent(all[2] as OmegaMessage), true)
  })

  it('unsubscribing the last handler sends unsubscribe upstream', () => {
    const { client, sockets } = harness()
    const unsub = client.subscribeTopic('risk', () => {})
    client.connect()
    sockets[0].open()
    unsub()
    assert.deepEqual(sockets[0].sentJson().at(-1), { type: 'unsubscribe', channels: ['risk'] })
  })
})

describe('OmegaWebSocket reconnect / backoff / auth', () => {
  it('backs off exponentially, resubscribes on reconnect, stops on disconnect', () => {
    const { client, sockets, timers } = harness()
    client.subscribeTopic('prices', () => {})
    client.connect()
    sockets[0].open()
    sockets[0].close()
    assert.equal(timers.length, 1)
    assert.equal(timers[0].ms, 1000)
    timers[0].fn() // reconnect attempt
    assert.equal(sockets.length, 2)
    sockets[1].close() // fails before open
    assert.equal(timers[1].ms, 2000)
    timers[1].fn()
    sockets[2].open()
    assert.deepEqual(sockets[2].sentJson(), [{ type: 'subscribe', channels: ['prices'] }])
    client.disconnect()
    const timerCount = timers.length
    sockets[2].onclose?.()
    assert.equal(timers.length, timerCount, 'no reconnect after disconnect')
  })

  it('appends tokenProvider token per attempt, omits when absent', () => {
    const withToken = harness({ tokenProvider: () => 'a b' })
    withToken.client.connect()
    assert.equal(withToken.sockets[0].url, 'ws://gateway.test/ws?token=a%20b')
    const without = harness()
    without.client.connect()
    assert.equal(without.sockets[0].url, 'ws://gateway.test/ws')
  })
})

describe('OmegaWebSocket <-> TopicRouter wire compatibility', () => {
  it('client subscribe frames drive the real router; publish reaches handler', () => {
    const router = new TopicRouter({ now: () => 5 })
    const { client, sockets } = harness()
    const received: unknown[] = []
    const paper: unknown[] = []
    client.subscribeTopic('prices', (e) => received.push(e))
    client.onPaperStatus((s) => paper.push(s))
    client.connect()
    const sock = sockets[0]
    // Bridge: router sends -> client receives; client sends -> router handles.
    router.addClient('c1', (text: string) => sock.onmessage?.({ data: text }))
    sock.open()
    for (const frame of sock.sent) {
      const res = router.handleMessage('c1', frame)
      if (res) sock.receive(res)
    }
    assert.deepEqual(router.subscriptions('c1').sort(), ['paper', 'prices'])
    assert.equal(paper.length, 1, 'paper.status snapshot pushed on subscribe')
    assert.equal(router.publish('market.prices', { symbol: 'BTC/USD', price: 2 }), 1)
    assert.equal(router.publish('orders.fills', {}), 0, 'unsubscribed topic not delivered')
    assert.equal(received.length, 1)
  })
})
