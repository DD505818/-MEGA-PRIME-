'use client';

import { useEffect, useState } from 'react';
import { OmegaWebSocket, type PaperStatus } from '@/lib/omega-websocket';

/**
 * Gateway TopicRouter connection (replaces the old socket.io client, which
 * spoke a protocol no gateway in this repo implements). Subscribes to the
 * `paper` channel so mode is gateway-stated PAPER / LIVE LOCKED; callers
 * needing other topics should use OmegaWebSocket.subscribeTopic directly.
 * No token is read here: without an auth-layer tokenProvider the gateway
 * rejects the connection (4001) and `connected` stays false — fail closed.
 */
export function useWebSocket() {
  const [connected, setConnected] = useState(false);
  const [paperStatus, setPaperStatus] = useState<PaperStatus | null>(null);

  useEffect(() => {
    const client = new OmegaWebSocket();
    const unsubPaper = client.onPaperStatus(setPaperStatus);
    const unsub = client.subscribe((msg) => {
      if (msg.type === '__connected__') setConnected(true);
      if (msg.type === '__disconnected__') {
        setConnected(false);
        setPaperStatus(null);
      }
    });
    client.connect();
    return () => {
      unsub();
      unsubPaper();
      client.disconnect();
    };
  }, []);

  return { connected, paperStatus };
}
