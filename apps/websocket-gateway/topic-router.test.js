'use strict';

/** Tests for TopicRouter. Run: npm test (node --test). No deps required. */

const { describe, it } = require('node:test');
const assert = require('node:assert/strict');
const { TopicRouter, PAPER_TOPIC, paperStatus } = require('./topic-router');

function harness() {
  const router = new TopicRouter({ now: () => 1000 });
  const inbox = new Map();
  const add = (id, initial) => {
    inbox.set(id, []);
    router.addClient(id, (text) => inbox.get(id).push(JSON.parse(text)), initial);
  };
  return { router, inbox, add };
}

describe('TopicRouter subscriptions', () => {
  it('defaults new clients to the paper channel only', () => {
    const { router, add } = harness();
    add('a');
    assert.deepEqual(router.subscriptions('a'), ['paper']);
    assert.equal(router.wants(new Set(router.subscriptions('a')), PAPER_TOPIC), true);
    assert.equal(router.wants(new Set(router.subscriptions('a')), 'market.prices'), false);
  });

  it('accepts channels and direct topics, rejects unknown entries', () => {
    const { router, add } = harness();
    add('a');
    const res = router.subscribe('a', ['prices', 'risk.alerts', 'nope', 42, 'prices']);
    assert.deepEqual(res.accepted, ['prices', 'risk.alerts']);
    assert.deepEqual(res.rejected, ['nope', '42']);
    assert.deepEqual(router.subscriptions('a'), ['paper', 'prices', 'risk.alerts']);
  });

  it('unsubscribe removes only named entries', () => {
    const { router, add } = harness();
    add('a');
    router.subscribe('a', ['prices', 'risk']);
    const res = router.unsubscribe('a', ['prices', 'orders']);
    assert.deepEqual(res.removed, ['prices']);
    assert.deepEqual(router.subscriptions('a'), ['paper', 'risk']);
  });
});

describe('TopicRouter publish routing', () => {
  it('delivers only to clients subscribed via channel, topic, or all', () => {
    const { router, inbox, add } = harness();
    add('chan'); router.subscribe('chan', ['prices']);
    add('topic'); router.subscribe('topic', ['market.prices']);
    add('all'); router.subscribe('all', ['all']);
    add('none');
    const delivered = router.publish('market.prices', { symbol: 'BTC/USD', price: 1 });
    assert.equal(delivered, 3);
    for (const id of ['chan', 'topic', 'all']) {
      assert.equal(inbox.get(id).length, 1, id);
      assert.deepEqual(inbox.get(id)[0], {
        type: 'event', topic: 'market.prices', ts: 1000,
        data: { symbol: 'BTC/USD', price: 1 },
      });
    }
    assert.equal(inbox.get('none').length, 0);
  });

  it('stops delivering after unsubscribe and after removeClient', () => {
    const { router, inbox, add } = harness();
    add('a'); router.subscribe('a', ['prices']);
    router.unsubscribe('a', ['prices']);
    assert.equal(router.publish('market.prices', {}), 0);
    router.subscribe('a', ['prices']);
    router.removeClient('a');
    assert.equal(router.publish('market.prices', {}), 0);
    assert.equal(inbox.get('a').length, 0);
    assert.equal(router.clientCount, 0);
  });

  it('a throwing send does not break delivery to other clients', () => {
    const { router, inbox, add } = harness();
    router.addClient('bad', () => { throw new Error('closed'); }, ['all']);
    add('good', ['all']);
    assert.equal(router.publish('risk.alerts', { level: 'x' }), 1);
    assert.equal(inbox.get('good').length, 1);
  });
});

describe('TopicRouter paper.status + control frames', () => {
  it('paperStatus is PAPER / live-locked with no account fields', () => {
    assert.deepEqual(paperStatus(7), {
      mode: 'PAPER', liveLocked: true, executionAuthority: 'none', ts: 7,
    });
  });

  it('sendPaperStatus only sends to paper subscribers', () => {
    const { router, inbox, add } = harness();
    add('a');
    add('b', ['prices']);
    assert.equal(router.sendPaperStatus('a'), true);
    assert.equal(router.sendPaperStatus('b'), false);
    assert.equal(inbox.get('a')[0].topic, PAPER_TOPIC);
    assert.equal(inbox.get('a')[0].data.mode, 'PAPER');
    assert.equal(inbox.get('b').length, 0);
  });

  it('handleMessage: subscribe replies + pushes paper snapshot; ping/pong', () => {
    const { router, inbox, add } = harness();
    add('a', []);
    const res = router.handleMessage('a', JSON.stringify({ type: 'subscribe', channels: ['paper', 'bogus'] }));
    assert.equal(res.type, 'subscribed');
    assert.deepEqual(res.accepted, ['paper']);
    assert.deepEqual(res.rejected, ['bogus']);
    assert.equal(inbox.get('a').length, 1);
    assert.equal(inbox.get('a')[0].topic, PAPER_TOPIC);
    assert.deepEqual(router.handleMessage('a', '{"type":"ping"}'), { type: 'pong', ts: 1000 });
    const un = router.handleMessage('a', { type: 'unsubscribe', channels: ['paper'] });
    assert.equal(un.type, 'unsubscribed');
    assert.deepEqual(un.removed, ['paper']);
  });

  it('handleMessage: malformed and unknown frames get explicit errors', () => {
    const { router, add } = harness();
    add('a');
    assert.equal(router.handleMessage('a', 'not json').error, 'invalid_json');
    assert.equal(router.handleMessage('a', '{}').error, 'missing_type');
    assert.equal(router.handleMessage('a', '{"type":"order"}').error, 'unknown_type:order');
  });
});
