export const APP_NAME = 'ΩMEGA PRIME Δ';
/**
 * Gateway TopicRouter channels (apps/websocket-gateway/topic-router.js).
 * Replaces the old socket.io STREAM_EVENTS names, which no gateway emitted.
 */
export const STREAM_CHANNELS = [
  'signals',
  'orders',
  'risk',
  'prices',
  'portfolio',
  'paper',
] as const;
