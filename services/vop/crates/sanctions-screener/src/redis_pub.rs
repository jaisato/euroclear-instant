//! Minimal async RESP2 Redis publisher for the pre-screened sanctions directory
//! (`SET sanc:{iban_hash} <json> EX <ttl>`).
//!
//! Supports `redis://[user:pass@]host[:port][/db][?query]`, IPv6 bracketed
//! literals (`redis://[::1]:6379/0`), Redis 6+ ACL `AUTH <user> <pass>`,
//! percent-decoded credentials, redacted error messages (never echoing
//! passwords), per-chunk I/O timeouts, and strict `+OK\r\n` reply validation.

use crate::engine::{DirectoryRecord, redis_key};
use std::time::Duration;
use tokio::{
    io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader},
    net::TcpStream,
};

/// Upper bound on a single RESP2 status reply line to guard against rogue peers.
const MAX_REPLY_LINE_BYTES: usize = 4096;

/// Parsed `redis://` connection parameters.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RedisTarget {
    /// Hostname or IP address (unbracketed for IPv6).
    pub host: String,
    /// TCP port (default `6379`).
    pub port: u16,
    /// Optional Redis 6+ ACL username.
    pub username: Option<String>,
    /// Optional password.
    pub password: Option<String>,
    /// Logical database index (`0..=15`).
    pub db: u8,
}

/// Errors returned by [`RedisPublisher`].
#[derive(Debug, thiserror::Error)]
pub enum RedisError {
    /// Invalid `redis://` URL (never contains raw credentials).
    #[error("invalid REDIS_URL: {0}")]
    InvalidUrl(&'static str),
    /// Network or framing I/O failure.
    #[error("redis I/O error: {0}")]
    Io(String),
    /// Redis server returned an unexpected or `-ERR ...` reply.
    #[error("redis server error: {0}")]
    Protocol(String),
    /// Operation exceeded the configured per-step timeout.
    #[error("redis operation timed out")]
    Timeout,
}

impl RedisTarget {
    /// Parses `redis://[user:pass@]host[:port][/db][?query]`.
    pub fn parse(raw: &str) -> Result<Self, RedisError> {
        let trimmed = raw.trim();
        let rest = trimmed
            .strip_prefix("redis://")
            .ok_or(RedisError::InvalidUrl("must start with redis://"))?;

        // Strip query string (?...) and fragment (#...) before parsing host/db.
        let without_query = rest.split(['?', '#']).next().unwrap_or(rest);

        let (auth_part, host_db) = match without_query.rsplit_once('@') {
            Some((a, b)) => (Some(a), b),
            None => (None, without_query),
        };

        let (username, password) = match auth_part {
            None => (None, None),
            Some(auth) => match auth.split_once(':') {
                Some((u, p)) => (
                    (!u.is_empty()).then(|| percent_decode(u)).transpose()?,
                    (!p.is_empty()).then(|| percent_decode(p)).transpose()?,
                ),
                None => (
                    None,
                    (!auth.is_empty())
                        .then(|| percent_decode(auth))
                        .transpose()?,
                ),
            },
        };

        let (host_port, db_part) = match host_db.split_once('/') {
            Some((hp, db)) => (hp, Some(db)),
            None => (host_db, None),
        };

        let (host, port) = parse_host_port(host_port)?;

        let db = match db_part.filter(|s| !s.is_empty()) {
            None => 0,
            Some(s) => s
                .parse::<u8>()
                .ok()
                .filter(|&n| n <= 15)
                .ok_or(RedisError::InvalidUrl("db must be 0..=15"))?,
        };

        Ok(Self {
            host,
            port,
            username,
            password,
            db,
        })
    }
}

fn parse_host_port(host_port: &str) -> Result<(String, u16), RedisError> {
    if let Some(after_open) = host_port.strip_prefix('[') {
        let (ipv6, tail) = after_open
            .split_once(']')
            .ok_or(RedisError::InvalidUrl("unclosed IPv6 bracket"))?;
        if ipv6.is_empty() {
            return Err(RedisError::InvalidUrl("missing IPv6 host"));
        }
        let port = if tail.is_empty() {
            6379
        } else if let Some(p) = tail.strip_prefix(':') {
            p.parse::<u16>()
                .map_err(|_| RedisError::InvalidUrl("invalid port"))?
        } else {
            return Err(RedisError::InvalidUrl(
                "unexpected characters after IPv6 host",
            ));
        };
        return Ok((ipv6.to_owned(), port));
    }

    let (host, port) = match host_port.rsplit_once(':') {
        Some((h, p)) => {
            let port = p
                .parse::<u16>()
                .map_err(|_| RedisError::InvalidUrl("invalid port"))?;
            (h, port)
        }
        None => (host_port, 6379),
    };
    if host.is_empty() {
        return Err(RedisError::InvalidUrl("missing host"));
    }
    Ok((host.to_owned(), port))
}

fn percent_decode(input: &str) -> Result<String, RedisError> {
    let bytes = input.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' {
            if i + 2 >= bytes.len() {
                return Err(RedisError::InvalidUrl("invalid percent-encoding"));
            }
            let hi = from_hex(bytes[i + 1])?;
            let lo = from_hex(bytes[i + 2])?;
            out.push((hi << 4) | lo);
            i += 3;
        } else {
            out.push(bytes[i]);
            i += 1;
        }
    }
    String::from_utf8(out).map_err(|_| RedisError::InvalidUrl("invalid UTF-8 in credentials"))
}

fn from_hex(b: u8) -> Result<u8, RedisError> {
    match b {
        b'0'..=b'9' => Ok(b - b'0'),
        b'a'..=b'f' => Ok(b - b'a' + 10),
        b'A'..=b'F' => Ok(b - b'A' + 10),
        _ => Err(RedisError::InvalidUrl("invalid percent-encoding hex")),
    }
}

/// Publishes pre-screened sanctions decisions to Redis using RESP2 pipelining.
#[derive(Debug, Clone)]
pub struct RedisPublisher {
    target: RedisTarget,
    timeout: Duration,
}

impl RedisPublisher {
    /// Creates a publisher targeting `redis_url` with per-step I/O `timeout`.
    pub fn from_url(redis_url: &str, timeout: Duration) -> Result<Self, RedisError> {
        Ok(Self {
            target: RedisTarget::parse(redis_url)?,
            timeout,
        })
    }

    /// Writes `(iban_hash, DirectoryRecord)` pairs to Redis with expiry `ttl_secs`.
    /// Each connection handshake and each 64-key pipeline chunk is bounded by
    /// `self.timeout` so large portfolios never trip a single global deadline.
    pub async fn publish_batch(
        &self,
        records: &[(String, DirectoryRecord)],
        ttl_secs: u64,
    ) -> Result<usize, RedisError> {
        if records.is_empty() {
            return Ok(0);
        }

        let stream = tokio::time::timeout(
            self.timeout,
            TcpStream::connect((self.target.host.as_str(), self.target.port)),
        )
        .await
        .map_err(|_| RedisError::Timeout)?
        .map_err(|e| RedisError::Io(e.to_string()))?;

        let (read_half, mut write_half) = stream.into_split();
        let mut reader = BufReader::new(read_half);

        if let Some(pw) = self.target.password.as_deref() {
            let auth_fut = async {
                match self.target.username.as_deref() {
                    Some(user) => write_resp_cmd(&mut write_half, &["AUTH", user, pw]).await?,
                    None => write_resp_cmd(&mut write_half, &["AUTH", pw]).await?,
                }
                expect_ok(&mut reader).await
            };
            tokio::time::timeout(self.timeout, auth_fut)
                .await
                .map_err(|_| RedisError::Timeout)??;
        }
        if self.target.db > 0 {
            let db_str = self.target.db.to_string();
            let select_fut = async {
                write_resp_cmd(&mut write_half, &["SELECT", &db_str]).await?;
                expect_ok(&mut reader).await
            };
            tokio::time::timeout(self.timeout, select_fut)
                .await
                .map_err(|_| RedisError::Timeout)??;
        }

        let ttl_str = ttl_secs.max(1).to_string();
        for chunk in records.chunks(64) {
            let mut pipeline = Vec::with_capacity(chunk.len() * 160);
            for (iban_hash, record) in chunk {
                let key = redis_key(iban_hash);
                let json =
                    serde_json::to_string(record).map_err(|e| RedisError::Io(e.to_string()))?;
                encode_resp_cmd(&mut pipeline, &["SET", &key, &json, "EX", &ttl_str]);
            }
            let chunk_fut = async {
                write_half
                    .write_all(&pipeline)
                    .await
                    .map_err(|e| RedisError::Io(e.to_string()))?;
                write_half
                    .flush()
                    .await
                    .map_err(|e| RedisError::Io(e.to_string()))?;
                for _ in chunk {
                    expect_ok(&mut reader).await?;
                }
                Ok::<(), RedisError>(())
            };
            tokio::time::timeout(self.timeout, chunk_fut)
                .await
                .map_err(|_| RedisError::Timeout)??;
        }

        Ok(records.len())
    }
}

fn encode_resp_cmd(buf: &mut Vec<u8>, args: &[&str]) {
    use std::io::Write as _;
    let _ = write!(buf, "*{}\r\n", args.len());
    for arg in args {
        let _ = write!(buf, "${}\r\n{}\r\n", arg.len(), arg);
    }
}

async fn write_resp_cmd<W: AsyncWriteExt + Unpin>(
    writer: &mut W,
    args: &[&str],
) -> Result<(), RedisError> {
    let mut buf = Vec::with_capacity(64);
    encode_resp_cmd(&mut buf, args);
    writer
        .write_all(&buf)
        .await
        .map_err(|e| RedisError::Io(e.to_string()))?;
    writer
        .flush()
        .await
        .map_err(|e| RedisError::Io(e.to_string()))
}

async fn expect_ok<R: AsyncBufReadExt + Unpin>(reader: &mut R) -> Result<(), RedisError> {
    let mut line = String::new();
    let n = reader
        .take(MAX_REPLY_LINE_BYTES as u64)
        .read_line(&mut line)
        .await
        .map_err(|e| RedisError::Io(e.to_string()))?;
    if n == 0 {
        return Err(RedisError::Io("unexpected EOF from redis".into()));
    }
    if line == "+OK\r\n" {
        return Ok(());
    }
    Err(RedisError::Protocol(line.trim().to_owned()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::engine::SanctionsDecision;
    use tokio::net::TcpListener;
    use uuid::Uuid;

    #[test]
    fn parses_ipv4_ipv6_acl_percent_encoded_and_query_urls() {
        assert_eq!(
            RedisTarget::parse("redis://localhost").expect("default"),
            RedisTarget {
                host: "localhost".into(),
                port: 6379,
                username: None,
                password: None,
                db: 0,
            }
        );
        assert_eq!(
            RedisTarget::parse("redis://:s%40cret@redis:26379/2?dial_timeout=5s").expect("full"),
            RedisTarget {
                host: "redis".into(),
                port: 26379,
                username: None,
                password: Some("s@cret".into()),
                db: 2,
            }
        );
        assert_eq!(
            RedisTarget::parse("redis://acluser:p%3Aw@[::1]:6380/1").expect("ipv6 acl"),
            RedisTarget {
                host: "::1".into(),
                port: 6380,
                username: Some("acluser".into()),
                password: Some("p:w".into()),
                db: 1,
            }
        );
        assert_eq!(
            RedisTarget::parse("redis://[::1]/0").expect("ipv6 default port"),
            RedisTarget {
                host: "::1".into(),
                port: 6379,
                username: None,
                password: None,
                db: 0,
            }
        );
        for bad in [
            "http://localhost:6379",
            "redis://:6379",
            "redis://localhost:badport",
            "redis://localhost:6379/99",
            "redis://[::1",
            "redis://[]",
            "redis://[::1]junk",
            "redis://:secret%ZZ@localhost:6379",
            "redis://:secret%@localhost:6379",
        ] {
            let err = RedisTarget::parse(bad).expect_err(bad);
            assert!(
                !err.to_string().contains("secret"),
                "error must redact credentials: {err}"
            );
        }
    }

    #[tokio::test]
    async fn publishes_resp2_acl_auth_select_and_set_with_ttl() {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");

        let server = tokio::spawn(async move {
            let (mut sock, _) = listener.accept().await.expect("accept");
            let mut captured = Vec::new();
            let mut buf = [0_u8; 4096];
            let n = sock.read(&mut buf).await.expect("read auth");
            captured.extend_from_slice(&buf[..n]);
            sock.write_all(b"+OK\r\n").await.expect("ok auth");

            let n = sock.read(&mut buf).await.expect("read select");
            captured.extend_from_slice(&buf[..n]);
            sock.write_all(b"+OK\r\n").await.expect("ok select");

            let n = sock.read(&mut buf).await.expect("read sets");
            captured.extend_from_slice(&buf[..n]);
            sock.write_all(b"+OK\r\n+OK\r\n").await.expect("ok sets");
            String::from_utf8(captured).expect("utf8")
        });

        let publisher = RedisPublisher::from_url(
            &format!("redis://screener:p%40w@{addr}/1"),
            Duration::from_secs(2),
        )
        .expect("url");
        assert_eq!(publisher.publish_batch(&[], 60).await.expect("empty"), 0);

        let run_id = Uuid::new_v4();
        let records = vec![
            (
                "abcd".repeat(16),
                DirectoryRecord {
                    decision: SanctionsDecision::Clear,
                    run_id,
                    matched_entry_id: String::new(),
                    screened_at_unix: 1_700_000_000,
                },
            ),
            (
                "1234".repeat(16),
                DirectoryRecord {
                    decision: SanctionsDecision::Blocked,
                    run_id,
                    matched_entry_id: "EU.9001.01".into(),
                    screened_at_unix: 1_700_000_000,
                },
            ),
        ];
        let count = publisher
            .publish_batch(&records, 172_800)
            .await
            .expect("publish");
        assert_eq!(count, 2);

        let wire = server.await.expect("join");
        assert!(
            wire.contains("*3\r\n$4\r\nAUTH\r\n$8\r\nscreener\r\n$3\r\np@w\r\n"),
            "{wire}"
        );
        assert!(wire.contains("SELECT\r\n$1\r\n1\r\n"), "{wire}");
        assert!(wire.contains("sanc:1234"), "{wire}");
        assert!(wire.contains("\"BLOCKED\""), "{wire}");
        assert!(wire.contains("172800"), "{wire}");
    }

    #[tokio::test]
    async fn handles_redis_protocol_errors_and_eof() {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let server = tokio::spawn(async move {
            let (mut sock, _) = listener.accept().await.expect("accept");
            let mut buf = [0_u8; 512];
            let _ = sock.read(&mut buf).await;
            sock.write_all(b"-ERR readonly replica\r\n")
                .await
                .expect("write err");
        });

        let publisher =
            RedisPublisher::from_url(&format!("redis://{addr}"), Duration::from_secs(1))
                .expect("url");
        let rec = vec![(
            "a".repeat(64),
            DirectoryRecord {
                decision: SanctionsDecision::Clear,
                run_id: Uuid::new_v4(),
                matched_entry_id: String::new(),
                screened_at_unix: 1,
            },
        )];
        let err = publisher
            .publish_batch(&rec, 60)
            .await
            .expect_err("must fail");
        assert!(matches!(err, RedisError::Protocol(_)));
        server.await.expect("join");
    }
}
