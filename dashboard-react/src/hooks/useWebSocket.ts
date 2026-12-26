import { useEffect } from 'react'
import { omegaWS, isOmegaEvent } from '../services/ws'
import { useAppStore } from '../store/useAppStore'

interface TickData {
  symbol: string
  price: number
  bid: number
  ask: number
  volume: number
  change_24h: number
  ts: number
}

function asTick(data: Record<string, unknown>): TickData | null {
  if (typeof data.symbol !== 'string' || typeof data.price !== 'number') return null
  return {
    symbol: data.symbol,
    price: data.price,
    bid: typeof data.bid === 'number' ? data.bid : data.price,
    ask: typeof data.ask === 'number' ? data.ask : data.price,
    volume: typeof data.volume === 'number' ? data.volume : 0,
    change_24h: typeof data.change_24h === 'number' ? data.change_24h : 0,
    ts: typeof data.ts === 'number' ? data.ts : Date.now(),
  }
}

/**
 * Wires OmegaWebSocket (gateway TopicRouter protocol) into the app store:
 * subscribes to `prices` (market.prices events -> ticks) and `paper`
 * (paper.status -> mode stays PAPER; a non-PAPER statement is never
 * applied, LIVE stays locked). Legacy gateway-api tick/ping frames are
 * still understood. Latency is measured with client ping -> gateway pong.
 */
export function useWebSocket() {
  const updateTick = useAppStore((s) => s.updateTick)
  const setWsStatus = useAppStore((s) => s.setWsStatus)
  const setMode = useAppStore((s) => s.setMode)

  useEffect(() => {
    let pingTs = 0

    const unsubPrices = omegaWS.subscribeTopic('prices', (event) => {
      const tick = asTick(event.data)
      if (tick) updateTick(tick)
    })
    const unsubPaper = omegaWS.onPaperStatus((status) => {
      // Only an explicit PAPER statement is applied. Anything else leaves
      // the store untouched (fail closed, LIVE locked).
      if (status.mode === 'PAPER' && status.liveLocked) setMode('paper')
    })
    const unsub = omegaWS.subscribe((msg) => {
      if (msg.type === '__connected__') {
        setWsStatus(true, 0)
        pingTs = Date.now()
        omegaWS.ping()
      } else if (msg.type === '__disconnected__') {
        setWsStatus(false, 0)
      } else if (msg.type === 'pong') {
        setWsStatus(true, pingTs ? Date.now() - pingTs : 0)
      } else if (msg.type === 'tick') {
        const tick = asTick(msg as Record<string, unknown>)
        if (tick) updateTick(tick)
      } else if (msg.type === 'ping') {
        omegaWS.send({ type: 'pong' })
      } else if (isOmegaEvent(msg)) {
        // Other topics (signals/risk/portfolio) are routed to their own
        // subscribeTopic handlers; nothing to do here.
      }
    })

    omegaWS.connect()
    return () => {
      unsub()
      unsubPrices()
      unsubPaper()
      omegaWS.disconnect()
    }
  }, [updateTick, setWsStatus, setMode])
}
