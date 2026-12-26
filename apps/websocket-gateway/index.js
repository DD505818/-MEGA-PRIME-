'use strict';

/**
 * ΩMEGA PRIME Δ — WebSocket Gateway
 *
 * Bridges Kafka topics to authenticated WebSocket clients in real time.
 * Topics consumed: signals.raw, signals.approved, signals.rejected,
 *                  orders.fills, risk.alerts, emergency.halt, market.prices
 *
 * Authentication: JWT Bearer in query param `token` or Authorization header.
 * Routing lives in ./topic-router.js (TopicRouter): clients subscribe to
 * channels/topics via { type:'subscribe', channels:[] }, unsubscribe likewise,
 * and start subscribed to the gateway-local `paper.status` topic only
 * (PAPER / LIVE LOCKED statement, no account data).
 */

const { Kafka } = require('kafkajs');
const fs = require('fs');
const { createClient } = require('redis');
const WebSocket = require('ws');
const express = require('express');
const { v4: uuidv4 } = require('uuid');
const {
  resolveJwtSecret,
  verifyToken,
  parseAllowedOrigins,
  isWsOriginAllowed,
  corsMiddleware,
  GATEWAY_AUDIENCE,
} = require('./auth');
const { TopicRouter, KAFKA_TOPICS, CHANNEL_TOPICS } = require('./topic-router');

const KAFKA_BROKERS = (process.env.KAFKA_BROKERS || 'kafka:9092').split(',');
const KAFKA_PROTOCOL = (process.env.KAFKA_SECURITY_PROTOCOL || 'PLAINTEXT').toUpperCase();

function kafkaTransport() {
  const options = { brokers: KAFKA_BROKERS, clientId: 'ws-gateway' };
  if (KAFKA_PROTOCOL === 'SSL' || KAFKA_PROTOCOL === 'SASL_SSL') {
    const caPath = process.env.KAFKA_SSL_CA_LOCATION;
    options.ssl = caPath ? { ca: [fs.readFileSync(caPath, 'utf8')] } : true;
  }
  if (KAFKA_PROTOCOL === 'SASL_SSL' || KAFKA_PROTOCOL === 'SASL_PLAINTEXT') {
    options.sasl = {
      mechanism: (process.env.KAFKA_SASL_MECHANISM || 'plain').toLowerCase(),
      username: process.env.KAFKA_SASL_USERNAME,
      password: process.env.KAFKA_SASL_PASSWORD,
    };
  }
  return options;
}
const REDIS_URL = process.env.REDIS_URL || 'redis://redis:6379';
// Fail closed: the gateway must not start without a real JWT secret.
// resolveJwtSecret() throws on missing/denylisted/short values.
const JWT_SECRET = resolveJwtSecret();
// WS upgrade origins are pinned at startup from ALLOWED_ORIGINS.
const WS_ALLOWED_ORIGINS = parseAllowedOrigins();
const PORT = parseInt(process.env.PORT || '3001', 10);
let kafkaReady = false;

// Kafka topics to bridge (paper.status is gateway-local, not Kafka —
// see topic-router.js). Channel -> topic mapping also lives there.
const TOPICS = KAFKA_TOPICS;

const router = new TopicRouter();

// ── HTTP + WS server ──────────────────────────────────────────────────────────

const app = express();
// CORS is restricted to ALLOWED_ORIGINS. When unset, no CORS headers are
// emitted at all (fail closed) — browsers fall back to same-origin.
app.use(corsMiddleware());
app.get('/health', (req, res) => res.json({ status: 'live', clients: router.clientCount }));
app.get('/health/live', (req, res) => res.json({ status: 'live' }));
app.get('/health/ready', (req, res) => {
  const redisReady = redisClient?.isReady === true;
  if (!kafkaReady || !redisReady) {
    return res.status(503).json({
      status: 'not_ready',
      dependencies: { kafka: kafkaReady, redis: redisReady },
    });
  }
  return res.json({ status: 'ready' });
});
app.get('/metrics', (req, res) => res.json({ connected: router.clientCount, topics: TOPICS, channels: Object.keys(CHANNEL_TOPICS) }));

const server = app.listen(PORT, () => {
  console.log(`[ws-gateway] HTTP on :${PORT}`);
});

const wss = new WebSocket.Server({ server, path: '/ws' });

wss.on('connection', (ws, req) => {
  // Browser-origin enforcement on upgrade: a present but unlisted Origin
  // is rejected. (Absent Origin = non-browser tooling; JWT still required.)
  if (!isWsOriginAllowed(req.headers.origin, WS_ALLOWED_ORIGINS)) {
    ws.close(4003, 'Origin not allowed');
    return;
  }
  const token = extractToken(req);
  // Audience is pinned: only tokens minted for this gateway authenticate.
  const claims = verifyToken(JWT_SECRET, token, GATEWAY_AUDIENCE);
  if (!claims) {
    ws.close(4001, 'Unauthorized');
    return;
  }

  const clientId = uuidv4();
  router.addClient(clientId, (text) => {
    if (ws.readyState === WebSocket.OPEN) ws.send(text);
  });

  ws.send(JSON.stringify({ type: 'connected', clientId, ts: Date.now() }));
  router.sendPaperStatus(clientId);
  console.log(`[ws-gateway] client ${clientId} connected (total=${router.clientCount})`);

  ws.on('message', (data) => {
    const response = router.handleMessage(clientId, data.toString());
    if (response && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify(response));
    }
  });

  ws.on('close', () => {
    router.removeClient(clientId);
    console.log(`[ws-gateway] client ${clientId} disconnected (total=${router.clientCount})`);
  });

  ws.on('error', (err) => {
    console.error(`[ws-gateway] client ${clientId} error:`, err.message);
    router.removeClient(clientId);
  });
});

// ── Kafka consumer ────────────────────────────────────────────────────────────

const kafka = new Kafka(kafkaTransport());
const consumer = kafka.consumer({ groupId: 'ws-gateway' });

async function startKafka() {
  await consumer.connect();
  await consumer.subscribe({ topics: TOPICS, fromBeginning: false });
  kafkaReady = true;
  console.log('[ws-gateway] Kafka consumer connected, topics:', TOPICS.join(', '));

  await consumer.run({
    eachMessage: async ({ topic, message }) => {
      let payload;
      try {
        payload = JSON.parse(message.value.toString());
      } catch {
        payload = { raw: message.value.toString() };
      }

      router.publish(topic, payload);
    },
  });
}

// ── Redis health publisher ────────────────────────────────────────────────────

const redisClient = createClient({ url: REDIS_URL });
redisClient.connect().catch((err) =>
  console.warn('[ws-gateway] Redis connect error:', err.message)
);

setInterval(async () => {
  try {
    await redisClient.set('gateway:heartbeat', Date.now(), { EX: 10 });
  } catch {}
}, 5000);

// ── Token extraction ────────────────────────────────────────────────────────

function extractToken(req) {
  const url = new URL(req.url, `http://localhost:${PORT}`);
  const qp = url.searchParams.get('token');
  if (qp) return qp;
  const auth = req.headers['authorization'] || '';
  if (auth.startsWith('Bearer ')) return auth.slice(7);
  return null;
}

// NOTE: token verification lives in auth.js (verifyToken). The dev-token
// bypass was removed: there is no way to connect without a valid JWT.

// ── Startup ───────────────────────────────────────────────────────────────────

startKafka().catch((err) => {
  kafkaReady = false;
  console.error('[ws-gateway] Kafka startup error:', err.message);
  // Retry after 5s
  setTimeout(() => startKafka(), 5000);
});

process.on('SIGINT', async () => {
  console.log('[ws-gateway] Shutting down...');
  await consumer.disconnect();
  server.close();
  process.exit(0);
});
