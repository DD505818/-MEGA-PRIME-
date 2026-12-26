// Market Data Service — REAL Kraken spot data. No synthesis.
//
// Polls Kraken's public Ticker endpoint for XBT/USD and publishes:
//   market.raw    — full tick {exchange, symbol, price, bid, ask, volume,
//                   timestamp} (consumed by feature-engine)
//   market.prices — {symbol: price} map (consumed by portfolio-service for
//                   mark-to-market; 1B.4 made this topic real)
//   book_ts:*     — Redis freshness keys for risk Gate 5, written only
//                   after a real Kraken tick is parsed successfully.
//                   Three spellings of the same BTC/USD market, because
//                   the consumers spell it differently: "BTC/USD" (this
//                   service's own symbol), "XBTUSD" (PAPER UI path), and
//                   "BTCUSDT" (agent-service normalizer default — without
//                   this key every agent signal failed Gate 5).
//   book_spread:* — Redis spread keys for risk Gate 12, in basis points
//                   from the real bid/ask of the same tick. Gate 12 had no
//                   writer anywhere, so it could never fire.
//   broker:status — Redis broker-health key for risk Gate 4 (UP on a
//                   successful poll, DEGRADED after consecutive failures,
//                   TTL'd so a dead writer expires to unknown and Gate 4
//                   fails closed). In paper mode the "broker" is this
//                   Kraken reference feed.
//
// The previous build published synthetic random-walk "Binance" ticks with
// timestamp: 0. That fabrication is gone: every field below comes from the
// exchange response, and timestamp is the local receipt time in Unix ms.
// If Kraken is unreachable or the response is malformed, nothing is
// published — fail-silent on data, never synthetic.

use rdkafka::config::ClientConfig;
use rdkafka::producer::{FutureProducer, FutureRecord, Producer};
use serde_json::json;
use std::env;
use std::sync::{
    atomic::{AtomicBool, Ordering},
    Arc,
};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};

const KRAKEN_TICKER_URL: &str = "https://api.kraken.com/0/public/Ticker?pair=XBTUSD";
const KRAKEN_PAIR_KEY: &str = "XXBTZUSD";
const SYMBOL: &str = "BTC/USD";
const BOOK_TS_KEYS: [&str; 3] = ["book_ts:BTC/USD", "book_ts:XBTUSD", "book_ts:BTCUSDT"];
const SPREAD_KEYS: [&str; 3] = ["book_spread:BTC/USD", "book_spread:XBTUSD", "book_spread:BTCUSDT"];
const BROKER_STATUS_KEY: &str = "broker:status";
/// broker:status TTL: a dead writer expires to unknown within 30s, and
/// Gate 4 fails closed on unknown — a silent feed can never keep the
/// broker looking healthy.
const BROKER_STATUS_TTL_SECS: u64 = 30;
/// Consecutive failed Kraken polls before the feed is reported DEGRADED.
const DEGRADED_AFTER_FAILURES: u32 = 3;
const POLL_INTERVAL: Duration = Duration::from_secs(5);

/// PAPER/LIVE lock: terminate unless PAPER_MODE=true and
/// LIVE_TRADING_ENABLED is not "true". Mirrors apps/modelock (Go).
fn require_paper() {
    let is_true = |v: &str| v.trim().eq_ignore_ascii_case("true");
    let paper = env::var("PAPER_MODE").map(|v| is_true(&v)).unwrap_or(false);
    let live_flag = env::var("LIVE_TRADING_ENABLED")
        .map(|v| is_true(&v))
        .unwrap_or(false);
    if live_flag || !paper {
        eprintln!(
            "modelock: market-data-service refusing to start: PAPER_MODE must be \"true\" \
             and LIVE_TRADING_ENABLED must not be \"true\" (LIVE is locked)"
        );
        std::process::exit(1);
    }
    println!("modelock: market-data-service started in PAPER mode (LIVE locked)");
}

async fn serve_health(ready: Arc<AtomicBool>) -> std::io::Result<()> {
    let port = env::var("HEALTH_PORT").unwrap_or_else(|_| "8090".to_string());
    let listener = TcpListener::bind(format!("0.0.0.0:{port}")).await?;
    loop {
        let (mut stream, _) = listener.accept().await?;
        let ready = Arc::clone(&ready);
        tokio::spawn(async move {
            let mut request = [0_u8; 1024];
            let count = stream.read(&mut request).await.unwrap_or(0);
            let request = String::from_utf8_lossy(&request[..count]);
            let path = request.split_whitespace().nth(1).unwrap_or("");
            let (status, body) = match path {
                "/health/live" | "/health" => ("200 OK", r#"{"status":"live"}"#),
                "/health/ready" if ready.load(Ordering::Relaxed) => {
                    ("200 OK", r#"{"status":"ready"}"#)
                }
                "/health/ready" => (
                    "503 Service Unavailable",
                    r#"{"status":"not_ready","dependency":"kafka"}"#,
                ),
                _ => ("404 Not Found", r#"{"status":"not_found"}"#),
            };
            let response = format!(
                "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            let _ = stream.write_all(response.as_bytes()).await;
        });
    }
}

fn now_ms() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_millis() as u64
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct RedisTarget {
    addr: String,
    username: Option<String>,
    password: Option<String>,
    db: u8,
}

fn parse_redis_url(raw: &str) -> Result<RedisTarget, String> {
    let raw = raw.trim();
    if raw.is_empty() {
        return Err("REDIS_URL is empty".to_string());
    }
    if raw.starts_with("rediss://") {
        return Err("rediss:// is not supported by the freshness writer".to_string());
    }
    let rest = raw.strip_prefix("redis://").unwrap_or(raw);
    let (authority, db_part) = match rest.split_once('/') {
        Some((a, d)) => (a, Some(d)),
        None => (rest, None),
    };
    let (username, password, hostport) = match authority.rsplit_once('@') {
        Some((creds, hp)) => match creds.split_once(':') {
            Some((u, p)) => (
                if u.is_empty() { None } else { Some(u.to_string()) },
                Some(p.to_string()),
                hp,
            ),
            None => (None, Some(creds.to_string()), hp),
        },
        None => (None, None, authority),
    };
    if hostport.is_empty() || !hostport.contains(':') {
        return Err(format!("invalid Redis address: {hostport}"));
    }
    let db = match db_part {
        None | Some("") => 0,
        Some(d) => d
            .trim()
            .parse::<u8>()
            .map_err(|_| format!("invalid Redis db: {d}"))?,
    };
    Ok(RedisTarget {
        addr: hostport.to_string(),
        username,
        password,
        db,
    })
}

fn resp_command(parts: &[&str]) -> Vec<u8> {
    let mut out = format!("*{}\r\n", parts.len()).into_bytes();
    for part in parts {
        out.extend_from_slice(format!("${}\r\n", part.len()).as_bytes());
        out.extend_from_slice(part.as_bytes());
        out.extend_from_slice(b"\r\n");
    }
    out
}

async fn redis_command(stream: &mut TcpStream, parts: &[&str]) -> std::io::Result<()> {
    stream.write_all(&resp_command(parts)).await?;
    let mut buf = [0_u8; 1024];
    let n = tokio::time::timeout(Duration::from_secs(2), stream.read(&mut buf))
        .await
        .map_err(|_| std::io::Error::new(std::io::ErrorKind::TimedOut, "redis reply timed out"))??;
    let reply = String::from_utf8_lossy(&buf[..n]);
    if reply.starts_with('+') || reply.starts_with(':') {
        Ok(())
    } else {
        Err(std::io::Error::new(
            std::io::ErrorKind::InvalidData,
            format!("redis rejected command: {}", reply.trim()),
        ))
    }
}

async fn write_book_ts(target: &RedisTarget, ts_ms: u64) -> std::io::Result<()> {
    let ts = ts_ms.to_string();
    let kvs: Vec<(&str, String, Option<u64>)> = BOOK_TS_KEYS
        .iter()
        .map(|k| (*k, ts.clone(), None))
        .collect();
    write_kvs(target, &kvs).await
}

/// Spread in basis points from a real bid/ask. None when the quote is
/// unusable (non-positive or crossed), so Gate 12 never enforces on garbage.
fn spread_bps(bid: f64, ask: f64) -> Option<f64> {
    if !(bid > 0.0) || !(ask > bid) {
        return None;
    }
    let mid = (bid + ask) / 2.0;
    Some((ask - bid) / mid * 10_000.0)
}

async fn write_spread(target: &RedisTarget, bps: f64) -> std::io::Result<()> {
    let value = format!("{bps:.4}");
    let kvs: Vec<(&str, String, Option<u64>)> = SPREAD_KEYS
        .iter()
        .map(|k| (*k, value.clone(), None))
        .collect();
    write_kvs(target, &kvs).await
}

async fn write_broker_status(target: &RedisTarget, status: &str) -> std::io::Result<()> {
    write_kvs(
        target,
        &[(BROKER_STATUS_KEY, status.to_string(), Some(BROKER_STATUS_TTL_SECS))],
    )
    .await
}

/// Write several keys over one Redis connection. Each entry is
/// (key, value, optional TTL seconds — SET ... EX <ttl> when present).
async fn write_kvs(target: &RedisTarget, kvs: &[(&str, String, Option<u64>)]) -> std::io::Result<()> {
    let mut stream = tokio::time::timeout(Duration::from_secs(2), TcpStream::connect(&target.addr))
        .await
        .map_err(|_| std::io::Error::new(std::io::ErrorKind::TimedOut, "redis connect timed out"))??;
    if let Some(password) = &target.password {
        match &target.username {
            Some(username) => redis_command(&mut stream, &["AUTH", username, password]).await?,
            None => redis_command(&mut stream, &["AUTH", password]).await?,
        }
    }
    if target.db > 0 {
        let db = target.db.to_string();
        redis_command(&mut stream, &["SELECT", &db]).await?;
    }
    for (key, value, ttl) in kvs {
        let ttl_s;
        let mut parts: Vec<&str> = vec!["SET", key, value];
        if let Some(secs) = ttl {
            ttl_s = secs.to_string();
            parts.push("EX");
            parts.push(&ttl_s);
        }
        redis_command(&mut stream, &parts).await?;
    }
    Ok(())
}

struct Tick {
    price: f64,
    bid: f64,
    ask: f64,
    volume: f64,
}

/// Fetch one real tick from Kraken's public API. Returns None on any
/// failure — the caller publishes nothing rather than fabricating data.
async fn fetch_kraken_tick(client: &reqwest::Client) -> Option<Tick> {
    let v: serde_json::Value = client.get(KRAKEN_TICKER_URL).send().await.ok()?.json().await.ok()?;
    parse_kraken_tick(&v)
}

/// Parse a Kraken Ticker response into a Tick. Pure function — unit-tested
/// below, because Kraken's nested response shape is the fragile part.
fn parse_kraken_tick(v: &serde_json::Value) -> Option<Tick> {
    if !v["error"].as_array().map(|e| e.is_empty()).unwrap_or(false) {
        eprintln!("kraken returned errors: {}", v["error"]);
        return None;
    }
    let pair = &v["result"][KRAKEN_PAIR_KEY];
    Some(Tick {
        price: pair["c"][0].as_str().and_then(|s| s.parse::<f64>().ok())?,
        bid: pair["b"][0].as_str().and_then(|s| s.parse::<f64>().ok())?,
        ask: pair["a"][0].as_str().and_then(|s| s.parse::<f64>().ok())?,
        volume: pair["c"][1].as_str().and_then(|s| s.parse::<f64>().ok()).unwrap_or(0.0),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    const SAMPLE: &str = r#"{"error":[],"result":{"XXBTZUSD":{"a":["82999.00000","1","1.000"],"b":["82998.90000","1","1.000"],"c":["82998.90000","0.00603612"],"v":["268.40588255","2862.86180275"],"p":["83083.21647","83278.12284"],"t":[18192,153218],"l":["82735.10000","82566.40000"],"h":["83581.70000","84338.10000"],"o":"83462.70000"}}}"#;

    #[test]
    fn parses_real_kraken_shape() {
        let v: serde_json::Value = serde_json::from_str(SAMPLE).unwrap();
        let tick = parse_kraken_tick(&v).expect("must parse the documented Kraken shape");
        assert!((tick.price - 82998.9).abs() < 1e-9);
        assert!((tick.bid - 82998.9).abs() < 1e-9);
        assert!((tick.ask - 82999.0).abs() < 1e-9);
        assert!(tick.volume > 0.0);
    }

    #[test]
    fn rejects_kraken_errors_and_garbage() {
        let err: serde_json::Value = serde_json::from_str(r#"{"error":["EQuery:Unknown asset pair"],"result":{}}"#).unwrap();
        assert!(parse_kraken_tick(&err).is_none());
        let empty: serde_json::Value = serde_json::from_str(r#"{}"#).unwrap();
        assert!(parse_kraken_tick(&empty).is_none());
    }

    #[test]
    fn parses_redis_url() {
        let target = parse_redis_url("redis://redis:6379").unwrap();
        assert_eq!(target.addr, "redis:6379");
        assert_eq!(target.db, 0);
        let target = parse_redis_url("redis://user:secret@127.0.0.1:6380/2").unwrap();
        assert_eq!(target.addr, "127.0.0.1:6380");
        assert_eq!(target.username.as_deref(), Some("user"));
        assert_eq!(target.password.as_deref(), Some("secret"));
        assert_eq!(target.db, 2);
        assert!(parse_redis_url("rediss://redis:6379").is_err());
    }

    #[test]
    fn spread_bps_from_real_quote() {
        // Kraken BTC/USD ~$0.10 wide on ~$83k is ~0.012 bps.
        let bps = spread_bps(82998.9, 82999.0).expect("usable quote");
        assert!((bps - 0.012048).abs() < 0.001, "bps={bps}");
        // 20 bps at $83k is ~$166 wide — the Gate 12 ceiling is far away.
        assert!(spread_bps(83000.0, 83166.0).unwrap() > 19.9);
    }

    #[test]
    fn spread_bps_rejects_garbage_quotes() {
        assert!(spread_bps(0.0, 82999.0).is_none());
        assert!(spread_bps(-1.0, 82999.0).is_none());
        assert!(spread_bps(82999.0, 82999.0).is_none()); // zero width
        assert!(spread_bps(82999.0, 82998.0).is_none()); // crossed
    }

    #[tokio::test]
    async fn writes_book_ts_keys() {
        let received = capture_writes(|t| async move { write_book_ts(&t, 1765000000123).await }).await;
        assert!(received.contains("book_ts:BTC/USD"));
        assert!(received.contains("book_ts:XBTUSD"));
        assert!(received.contains("book_ts:BTCUSDT"));
        assert!(received.contains("1765000000123"));
    }

    /// Shared fake-Redis harness: captures every command the writer sends.
    /// Replies +OK once per SET command seen, so coalesced TCP reads cannot
    /// starve the client's per-command reply read.
    async fn capture_writes<F, Fut>(write: F) -> String
    where
        F: FnOnce(RedisTarget) -> Fut,
        Fut: std::future::Future<Output = std::io::Result<()>>,
    {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        let server = tokio::spawn(async move {
            let (mut stream, _) = listener.accept().await.unwrap();
            let mut received = Vec::new();
            let mut replied_sets = 0usize;
            let mut buf = [0_u8; 4096];
            loop {
                match tokio::time::timeout(Duration::from_millis(200), stream.read(&mut buf)).await {
                    Ok(Ok(0)) | Ok(Err(_)) => break,
                    Ok(Ok(n)) => {
                        received.extend_from_slice(&buf[..n]);
                        let sets =
                            String::from_utf8_lossy(&received).matches("\r\nSET\r\n").count();
                        for _ in replied_sets..sets {
                            stream.write_all(b"+OK\r\n").await.unwrap();
                        }
                        replied_sets = sets;
                    }
                    Err(_) => break, // client done writing
                }
            }
            String::from_utf8_lossy(&received).to_string()
        });
        let target = RedisTarget {
            addr,
            username: None,
            password: None,
            db: 0,
        };
        write(target).await.unwrap();
        server.await.unwrap()
    }

    #[tokio::test]
    async fn writes_spread_keys() {
        let received = capture_writes(|t| async move { write_spread(&t, 0.012).await }).await;
        assert!(received.contains("book_spread:BTC/USD"));
        assert!(received.contains("book_spread:XBTUSD"));
        assert!(received.contains("book_spread:BTCUSDT"));
        assert!(received.contains("0.0120"));
    }

    #[tokio::test]
    async fn writes_broker_status_with_ttl() {
        let received = capture_writes(|t| async move { write_broker_status(&t, "UP").await }).await;
        assert!(received.contains("broker:status"));
        assert!(received.contains("UP"));
        assert!(received.contains("EX"));
        assert!(received.contains("30"));
    }
}

#[tokio::main]
async fn main() {
    // PAPER/LIVE lock: fail closed unless explicitly in paper mode.
    // LIVE is locked — no configuration can enable it.
    require_paper();

    let ready = Arc::new(AtomicBool::new(false));
    let health_ready = Arc::clone(&ready);
    tokio::spawn(async move {
        if let Err(error) = serve_health(health_ready).await {
            eprintln!("health server failed: {error}");
        }
    });

    let mut config = ClientConfig::new();
    config.set(
        "bootstrap.servers",
        env::var("KAFKA_BROKERS").unwrap_or_else(|_| "kafka:9092".to_string()),
    );
    for (env_key, kafka_key) in [
        ("KAFKA_SECURITY_PROTOCOL", "security.protocol"),
        ("KAFKA_SASL_MECHANISM", "sasl.mechanism"),
        ("KAFKA_SASL_USERNAME", "sasl.username"),
        ("KAFKA_SASL_PASSWORD", "sasl.password"),
        ("KAFKA_SSL_CA_LOCATION", "ssl.ca.location"),
    ] {
        if let Ok(value) = env::var(env_key) {
            config.set(kafka_key, value);
        }
    }
    let producer: FutureProducer = config.create().expect("Producer creation error");
    producer
        .client()
        .fetch_metadata(None, Duration::from_secs(5))
        .expect("Kafka metadata unavailable");
    ready.store(true, Ordering::Relaxed);

    let http = reqwest::Client::builder()
        .timeout(Duration::from_secs(10))
        .user_agent("omega-prime-market-data/1.0")
        .build()
        .expect("HTTP client build failed");

    let redis_target = match parse_redis_url(
        &env::var("REDIS_URL").unwrap_or_else(|_| "redis://redis:6379".to_string()),
    ) {
        Ok(target) => Some(target),
        Err(error) => {
            eprintln!("freshness writer disabled: {error} — Gate 5 stays fail-closed");
            None
        }
    };

    let mut consecutive_failures: u32 = 0;

    loop {
        match fetch_kraken_tick(&http).await {
            Some(tick) => {
                consecutive_failures = 0;
                let ts = now_ms();
                let raw = json!({
                    "exchange": "kraken",
                    "symbol": SYMBOL,
                    "price": tick.price,
                    "bid": tick.bid,
                    "ask": tick.ask,
                    "volume": tick.volume,
                    "timestamp": ts,
                });
                let raw_payload = raw.to_string();
                if let Err(e) = producer
                    .send(
                        FutureRecord::to("market.raw").payload(&raw_payload).key(SYMBOL),
                        Duration::from_secs(1),
                    )
                    .await
                {
                    eprintln!("market.raw publish failed: {e:?}");
                }

                let prices = json!({ SYMBOL: tick.price });
                let prices_payload = prices.to_string();
                if let Err(e) = producer
                    .send(
                        FutureRecord::to("market.prices").payload(&prices_payload).key(SYMBOL),
                        Duration::from_secs(1),
                    )
                    .await
                {
                    eprintln!("market.prices publish failed: {e:?}");
                }

                if let Some(target) = &redis_target {
                    if let Err(e) = write_book_ts(target, ts).await {
                        eprintln!("book_ts freshness write failed: {e} — Gate 5 stays fail-closed");
                    }
                    match spread_bps(tick.bid, tick.ask) {
                        Some(bps) => {
                            if let Err(e) = write_spread(target, bps).await {
                                eprintln!("book_spread write failed: {e} — Gate 12 has no fresh spread");
                            }
                        }
                        None => eprintln!("unusable bid/ask ({}/{}) — spread not published", tick.bid, tick.ask),
                    }
                    if let Err(e) = write_broker_status(target, "UP").await {
                        eprintln!("broker:status write failed: {e} — Gate 4 stays fail-closed");
                    }
                }
            }
            None => {
                eprintln!("kraken poll failed — publishing nothing (no synthetic fallback)");
                consecutive_failures += 1;
                if consecutive_failures >= DEGRADED_AFTER_FAILURES {
                    if let Some(target) = &redis_target {
                        if let Err(e) = write_broker_status(target, "DEGRADED").await {
                            eprintln!("broker:status DEGRADED write failed: {e}");
                        }
                    }
                }
            }
        }
        tokio::time::sleep(POLL_INTERVAL).await;
    }
}
