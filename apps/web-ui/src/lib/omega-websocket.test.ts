import { describe, expect, it } from 'vitest';
import { OmegaWebSocket, type WebSocketLike } from './omega-websocket';

class FakeSocket implements WebSocketLike {
  readyState = 0;
  sent: string[] = [];
  onopen: (() => void) | null = null;
  onclose: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  send(data: string) { this.sent.push(data); }
  close() { this.readyState = 3; this.onclose?.(); }
  open() { this.readyState = 1; this.onopen?.(); }
  receive(obj: unknown) { this.onmessage?.({ data: JSON.stringify(obj) }); }
}

describe('OmegaWebSocket (web-ui mirror of dashboard client)', () => {
  it('subscribes to paper by default and surfaces PAPER status', () => {
    const sock = new FakeSocket();
    const client = new OmegaWebSocket({
      url: 'ws://gateway.test/ws',
      webSocketFactory: () => sock,
    });
    const seen: unknown[] = [];
    client.onPaperStatus((s) => seen.push(s));
    client.connect();
    sock.open();
    expect(sock.sent.map((s) => JSON.parse(s))).toEqual([
      { type: 'subscribe', channels: ['paper'] },
    ]);
    sock.receive({
      type: 'event', topic: 'paper.status', ts: 1,
      data: { mode: 'PAPER', liveLocked: true, executionAuthority: 'none', ts: 1 },
    });
    expect(seen).toHaveLength(1);
    client.disconnect();
  });
});
