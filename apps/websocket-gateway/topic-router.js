'use strict';

/**
 * TopicRouter — topic/channel routing for the WebSocket gateway.
 *
 * Wire protocol (shared with the frontend OmegaWebSocket client in
 * dashboard-react/src/services/ws.ts and apps/web-ui/src/lib/omega-websocket.ts):
 *
 *   client -> gateway:
 *     { type: 'subscribe',   channels: ['prices', 'paper.status'] }
 *     { type: 'unsubscribe', channels: ['prices'] }
 *     { type: 'ping' }
 *   gateway -> client:
 *     { type: 'connected',    clientId, ts }
 *     { type: 'subscribed',   channels: [...accepted], rejected: [...], ts }
 *     { type: 'unsubscribed', channels: [...], ts }
 *     { type: 'event',        topic, ts, data }
 *     { type: 'pong',         ts }
 *     { type: 'error',        error, ts }
 *
 * A subscription entry is either a channel name (see CHANNEL_TOPICS) or a
 * direct topic name (see ALL_TOPICS). Unknown entries are rejected and
 * reported back, never silently accepted. New clients start subscribed to
 * the PAPER status channel only; everything else is explicit opt-in.
 *
 * `paper.status` is gateway-local (not a Kafka topic): the gateway publishes
 * it on connect and whenever a client subscribes to `paper`/`all`, so the UI
 * always renders mode from an explicit PAPER / LIVE-LOCKED statement rather
 * than a local default. It carries no balances, positions, or P&L.
 */

const KAFKA_TOPICS = [
  'signals.raw',
  'signals.fused',
  'signals.sized',
  'signals.approved',
  'signals.rejected',
  'orders.fills',
  'orders.routed',
  'risk.alerts',
  'emergency.halt',
  'market.prices',
  'portfolio.state',
];

const PAPER_TOPIC = 'paper.status';
const ALL_TOPICS = [...KAFKA_TOPICS, PAPER_TOPIC];

const CHANNEL_TOPICS = {
  signals: ['signals.raw', 'signals.fused', 'signals.sized', 'signals.approved', 'signals.rejected'],
  orders: ['orders.fills', 'orders.routed'],
  risk: ['risk.alerts', 'emergency.halt'],
  prices: ['market.prices'],
  portfolio: ['portfolio.state'],
  paper: [PAPER_TOPIC],
  all: ALL_TOPICS,
};

const MAX_SUBSCRIPTIONS = 32;

/** The only mode statement the gateway makes while LIVE is locked. */
function paperStatus(ts = Date.now()) {
  return { mode: 'PAPER', liveLocked: true, executionAuthority: 'none', ts };
}

class TopicRouter {
  constructor({ channelTopics = CHANNEL_TOPICS, now = () => Date.now() } = {}) {
    this.channelTopics = channelTopics;
    this.topics = new Set(Object.values(channelTopics).flat());
    this.now = now;
    /** @type {Map<string, {send: (text: string) => void, subscriptions: Set<string>}>} */
    this.clients = new Map();
  }

  get clientCount() {
    return this.clients.size;
  }

  /** Register a client. `send` receives one serialized JSON string. */
  addClient(id, send, initialSubscriptions = ['paper']) {
    const { accepted } = this._validate(initialSubscriptions);
    this.clients.set(id, { send, subscriptions: new Set(accepted) });
    return this.subscriptions(id);
  }

  removeClient(id) {
    return this.clients.delete(id);
  }

  subscriptions(id) {
    const client = this.clients.get(id);
    return client ? [...client.subscriptions] : [];
  }

  _validate(entries) {
    const accepted = [];
    const rejected = [];
    if (!Array.isArray(entries)) return { accepted, rejected: [String(entries)] };
    for (const entry of entries.slice(0, MAX_SUBSCRIPTIONS)) {
      if (typeof entry === 'string' && (entry in this.channelTopics || this.topics.has(entry))) {
        if (!accepted.includes(entry)) accepted.push(entry);
      } else {
        rejected.push(String(entry));
      }
    }
    if (entries.length > MAX_SUBSCRIPTIONS) {
      rejected.push(...entries.slice(MAX_SUBSCRIPTIONS).map(String));
    }
    return { accepted, rejected };
  }

  subscribe(id, entries) {
    const client = this.clients.get(id);
    if (!client) return { accepted: [], rejected: (entries || []).map(String) };
    const { accepted, rejected } = this._validate(entries);
    for (const entry of accepted) client.subscriptions.add(entry);
    return { accepted, rejected, channels: this.subscriptions(id) };
  }

  unsubscribe(id, entries) {
    const client = this.clients.get(id);
    if (!client) return { removed: [], channels: [] };
    const removed = [];
    for (const entry of Array.isArray(entries) ? entries : []) {
      if (client.subscriptions.delete(entry)) removed.push(entry);
    }
    return { removed, channels: this.subscriptions(id) };
  }

  /** Does a subscription set want `topic`? */
  wants(subscriptions, topic) {
    for (const entry of subscriptions) {
      if (entry === topic) return true;
      const mapped = this.channelTopics[entry];
      if (mapped && mapped.includes(topic)) return true;
    }
    return false;
  }

  _deliver(client, envelope) {
    try {
      client.send(envelope);
      return true;
    } catch {
      return false;
    }
  }

  /** Publish one event to every subscribed client. Returns delivery count. */
  publish(topic, data, ts = this.now()) {
    const envelope = JSON.stringify({ type: 'event', topic, ts, data });
    let delivered = 0;
    for (const client of this.clients.values()) {
      if (this.wants(client.subscriptions, topic) && this._deliver(client, envelope)) {
        delivered += 1;
      }
    }
    return delivered;
  }

  /** Send the PAPER status snapshot to one client (connect / subscribe). */
  sendPaperStatus(id) {
    const client = this.clients.get(id);
    if (!client || !this.wants(client.subscriptions, PAPER_TOPIC)) return false;
    const ts = this.now();
    return this._deliver(
      client,
      JSON.stringify({ type: 'event', topic: PAPER_TOPIC, ts, data: paperStatus(ts) }),
    );
  }

  /**
   * Handle one inbound client frame. Returns the control response object to
   * send back (or null). Malformed frames get an explicit error response
   * instead of being silently dropped.
   */
  handleMessage(id, raw) {
    let msg;
    try {
      msg = typeof raw === 'string' ? JSON.parse(raw) : raw;
    } catch {
      return { type: 'error', error: 'invalid_json', ts: this.now() };
    }
    if (!msg || typeof msg.type !== 'string') {
      return { type: 'error', error: 'missing_type', ts: this.now() };
    }
    switch (msg.type) {
      case 'subscribe': {
        const { accepted, rejected, channels } = this.subscribe(id, msg.channels);
        if (accepted.some((c) => c === 'paper' || c === 'all' || c === PAPER_TOPIC)) {
          this.sendPaperStatus(id);
        }
        return { type: 'subscribed', channels, accepted, rejected, ts: this.now() };
      }
      case 'unsubscribe': {
        const { removed, channels } = this.unsubscribe(id, msg.channels);
        return { type: 'unsubscribed', channels, removed, ts: this.now() };
      }
      case 'ping':
        return { type: 'pong', ts: this.now() };
      default:
        return { type: 'error', error: `unknown_type:${msg.type}`, ts: this.now() };
    }
  }
}

module.exports = {
  TopicRouter,
  KAFKA_TOPICS,
  PAPER_TOPIC,
  ALL_TOPICS,
  CHANNEL_TOPICS,
  MAX_SUBSCRIPTIONS,
  paperStatus,
};
