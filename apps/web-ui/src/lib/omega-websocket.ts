/**
 * OmegaWebSocket — typed client for the apps/websocket-gateway TopicRouter.
 * Mirror of dashboard-react/src/services/ws.ts (no shared package yet);
 * keep the wire protocol in sync with topic-router.js.
 *
 * Wire protocol (see apps/websocket-gateway/topic-router.js):
 *   client -> gateway: {type:'subscribe'|'unsubscribe', channels:[...]}
 *                      {type:'ping'}
 *   gateway -> client: {type:'connected'|'subscribed'|'unsubscribed'|'pong'|'error', ...}
 *                      {type:'event', topic, ts, data}
 *
 * Subscriptions are by channel ('prices', 'paper', ...) or direct topic
 * ('market.prices', 'paper.status', ...). Desired subscriptions are kept
 * locally and replayed on every (re)connect. Reconnect uses capped
 * exponential backoff and stops after an explicit disconnect().
 *
 * Auth: the gateway requires a JWT (aud 'ws-gateway') as `?token=`. Supply it
 * via the tokenProvider option from the app's auth layer — this client never
 * stores, logs, or hardcodes a credential. Without one the gateway closes
 * with 4001 and the client backs off (fail closed, no dev bypass).
 * PAPER-only: `paper.status` is the gateway's mode statement; this client
 * has no order/execution surface.
 */

export const OMEGA_TOPICS = [
  'signals.raw', 'signals.fused', 'signals.sized', 'signals.approved',
  'signals.rejected', 'orders.fills', 'orders.routed', 'risk.alerts',
  'emergency.halt', 'market.prices', 'portfolio.state', 'paper.status',
] as const
export type OmegaTopic = (typeof OMEGA_TOPICS)[number]

export const OMEGA_CHANNELS = [
  'signals', 'orders', 'risk', 'prices', 'portfolio', 'paper', 'all',
] as const
export type OmegaChannel = (typeof OMEGA_CHANNELS)[number]

export type Subscription = OmegaTopic | OmegaChannel

/** Channel -> topics, mirroring CHANNEL_TOPICS in topic-router.js. */
export const CHANNEL_TOPICS: Record<OmegaChannel, readonly OmegaTopic[]> = {
  signals: ['signals.raw', 'signals.fused', 'signals.sized', 'signals.approved', 'signals.rejected'],
  orders: ['orders.fills', 'orders.routed'],
  risk: ['risk.alerts', 'emergency.halt'],
  prices: ['market.prices'],
  portfolio: ['portfolio.state'],
  paper: ['paper.status'],
  all: OMEGA_TOPICS,
}

export interface PaperStatus {
  [key: string]: unknown
  mode: 'PAPER'
  liveLocked: true
  executionAuthority: 'none'
  ts: number
}

export interface OmegaEvent<T = Record<string, unknown>> {
  type: 'event'
  topic: OmegaTopic
  ts: number
  data: T
}

export type OmegaMessage =
  | OmegaEvent
  | { type: 'connected'; clientId: string; ts: number }
  | { type: 'subscribed'; channels: string[]; accepted: string[]; rejected: string[]; ts: number }
  | { type: 'unsubscribed'; channels: string[]; removed: string[]; ts: number }
  | { type: 'pong'; ts: number }
  | { type: 'error'; error: string; ts: number }
  // Legacy gateway-api frames, still understood by useWebSocket.
  | { type: 'tick'; [key: string]: unknown }
  | { type: 'ping'; [key: string]: unknown }
  | { type: '__connected__' }
  | { type: '__disconnected__' }

export type MessageHandler = (msg: OmegaMessage) => void
export type TopicHandler<T = Record<string, unknown>> = (event: OmegaEvent<T>) => void

export function isOmegaEvent(msg: OmegaMessage): msg is OmegaEvent {
  return msg.type === 'event' && typeof (msg as OmegaEvent).topic === 'string'
}

export function isPaperStatusEvent(msg: OmegaMessage): msg is OmegaEvent<PaperStatus> {
  if (!isOmegaEvent(msg) || msg.topic !== 'paper.status') return false
  const d = msg.data as Partial<PaperStatus>
  return d?.mode === 'PAPER' && d?.liveLocked === true
}

/** Minimal structural subset of WebSocket, injectable for tests. */
export interface WebSocketLike {
  readyState: number
  send(data: string): void
  close(): void
  onopen: (() => void) | null
  onclose: (() => void) | null
  onerror: (() => void) | null
  onmessage: ((ev: { data: unknown }) => void) | null
}

export interface OmegaWebSocketOptions {
  url?: string
  /** Called on each connect attempt; return null/undefined for no token. */
  tokenProvider?: () => string | null | undefined
  webSocketFactory?: (url: string) => WebSocketLike
  /** Backoff schedule in ms; the last value repeats. */
  backoffMs?: readonly number[]
  setTimeoutFn?: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>
  clearTimeoutFn?: (t: ReturnType<typeof setTimeout>) => void
}

const DEFAULT_WS_URL = process.env.NEXT_PUBLIC_WS_URL || 'ws://localhost:3001/ws'
const DEFAULT_BACKOFF = [1000, 2000, 4000, 8000, 8000] as const
const WS_OPEN = 1

export class OmegaWebSocket {
  private ws: WebSocketLike | null = null
  private handlers = new Set<MessageHandler>()
  private topicHandlers = new Map<Subscription, Set<TopicHandler>>()
  private desired = new Set<Subscription>()
  private attempt = 0
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null
  private running = false
  private readonly opts: Required<Omit<OmegaWebSocketOptions, 'tokenProvider'>> &
    Pick<OmegaWebSocketOptions, 'tokenProvider'>

  constructor(options: OmegaWebSocketOptions = {}) {
    this.opts = {
      url: options.url ?? DEFAULT_WS_URL,
      tokenProvider: options.tokenProvider,
      webSocketFactory:
        options.webSocketFactory ?? ((url) => new WebSocket(url) as unknown as WebSocketLike),
      backoffMs: options.backoffMs ?? DEFAULT_BACKOFF,
      setTimeoutFn: options.setTimeoutFn ?? ((fn, ms) => setTimeout(fn, ms)),
      clearTimeoutFn: options.clearTimeoutFn ?? ((t) => clearTimeout(t)),
    }
  }

  connect(): void {
    if (this.running) return
    this.running = true
    this._open()
  }

  disconnect(): void {
    this.running = false
    if (this.reconnectTimer) this.opts.clearTimeoutFn(this.reconnectTimer)
    this.reconnectTimer = null
    this.ws?.close()
    this.ws = null
  }

  get connected(): boolean {
    return this.ws?.readyState === WS_OPEN
  }

  /** Legacy all-messages subscription. Returns an unsubscribe function. */
  subscribe(fn: MessageHandler): () => void {
    this.handlers.add(fn)
    return () => this.handlers.delete(fn)
  }

  /**
   * Subscribe to a channel or topic. The subscription is replayed after
   * reconnects; removing the last handler for it unsubscribes upstream.
   */
  subscribeTopic<T = Record<string, unknown>>(
    subscription: Subscription,
    fn: TopicHandler<T>,
  ): () => void {
    let set = this.topicHandlers.get(subscription)
    if (!set) {
      set = new Set()
      this.topicHandlers.set(subscription, set)
    }
    set.add(fn as TopicHandler)
    if (!this.desired.has(subscription)) {
      this.desired.add(subscription)
      this._send({ type: 'subscribe', channels: [subscription] })
    }
    return () => {
      set.delete(fn as TopicHandler)
      if (set.size === 0) {
        this.topicHandlers.delete(subscription)
        this.desired.delete(subscription)
        this._send({ type: 'unsubscribe', channels: [subscription] })
      }
    }
  }

  /** Convenience: gateway PAPER / LIVE-LOCKED status statements. */
  onPaperStatus(fn: (status: PaperStatus) => void): () => void {
    return this.subscribeTopic<PaperStatus>('paper', (event) => {
      if (event.topic === 'paper.status') fn(event.data)
    })
  }

  send(data: Record<string, unknown>): void {
    this._send(data)
  }

  ping(): void {
    this._send({ type: 'ping' })
  }

  private _send(data: Record<string, unknown>): void {
    if (this.ws?.readyState === WS_OPEN) this.ws.send(JSON.stringify(data))
  }

  private _url(): string {
    const token = this.opts.tokenProvider?.()
    if (!token) return this.opts.url
    const sep = this.opts.url.includes('?') ? '&' : '?'
    return `${this.opts.url}${sep}token=${encodeURIComponent(token)}`
  }

  private _open(): void {
    let ws: WebSocketLike
    try {
      ws = this.opts.webSocketFactory(this._url())
    } catch {
      this._schedule()
      return
    }
    this.ws = ws
    ws.onopen = () => {
      this.attempt = 0
      // Replay desired subscriptions; default to PAPER status so mode is
      // always gateway-stated even if nothing else subscribed yet.
      const channels = this.desired.size > 0 ? [...this.desired] : ['paper']
      this._send({ type: 'subscribe', channels })
      this._emit({ type: '__connected__' })
    }
    ws.onclose = () => {
      if (this.ws === ws) this.ws = null
      this._emit({ type: '__disconnected__' })
      this._schedule()
    }
    ws.onerror = () => { /* handled by onclose */ }
    ws.onmessage = (ev) => {
      let msg: OmegaMessage
      try {
        msg = JSON.parse(String(ev.data)) as OmegaMessage
      } catch {
        return // ignore malformed frames
      }
      if (!msg || typeof msg.type !== 'string') return
      this._emit(msg)
      if (isOmegaEvent(msg)) this._route(msg)
    }
  }

  private _route(event: OmegaEvent): void {
    for (const [subscription, set] of this.topicHandlers) {
      const topics = (CHANNEL_TOPICS as Record<string, readonly string[]>)[subscription]
      if (subscription === event.topic || topics?.includes(event.topic)) {
        set.forEach((fn) => fn(event))
      }
    }
  }

  private _schedule(): void {
    if (!this.running || this.reconnectTimer) return
    const backoff = this.opts.backoffMs
    const delay = backoff[Math.min(this.attempt, backoff.length - 1)]
    this.attempt += 1
    this.reconnectTimer = this.opts.setTimeoutFn(() => {
      this.reconnectTimer = null
      if (this.running) this._open()
    }, delay)
  }

  private _emit(msg: OmegaMessage): void {
    this.handlers.forEach((fn) => fn(msg))
  }
}

export const omegaWS = new OmegaWebSocket()
