//! Minimal async RESP2 Redis publisher for the pre-screened sanctions directory
//! (`SET sanc:{iban_hash} <json> EX <ttl>`).
//!
//! Avoids heavy client dependency trees while supporting `redis://[:pass@]host[:port][/db]`,
//! bounded I/O timeouts, optional authentication/database selection, and
//! pipelined batch writes.

use crate::engine::{DirectoryRecord, redis_key};
use std::time::Duration;
use tokio::{
    io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
    net::TcpStream,
};

/// Parsed `redis://` connection parameters.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RedisTarget {
    /// Hostname or IP address.
    pub host: String,
    /// TCP port (default `6379`).
    pub port: u16,
    /// Optional password (from `redis://:pass@host` or `redis://user:pass@host`).
    pub password: Option<String>,
    /// Optional logical database index (`0..=15`).
    pub db: u8,
}

/// Errors returned by [`RedisPublisher`].
#[derive(Debug, thiserror::Error)]
pub enum RedisError {
    /// Invalid `redis://` URL.
    #[error("invalid REDIS_URL {0:?}: {1}")]
    InvalidUrl(String, &'static str),
    /// Network or framing I/O failure.
    #[error("redis I/O error: {0}")]
    Io(String),
    /// Redis server returned an `-ERR ...` reply.
    #[error("redis server error: {0}")]
    Protocol(String),
    /// Operation exceeded the configured timeout.
    #[error("redis operation timed out")]
    Timeout,
}

impl RedisTarget {
    /// Parses `redis://[user:pass@]host[:port][/db]`.
    pub fn parse(raw: &str) -> Result<Self, RedisError> {
        let rest = raw
            .trim()
            .strip_prefix("redis://")
            .ok_or_else(|| RedisError::InvalidUrl(raw.into(), "must start with redis://"))?;

        let (auth_part, host_db) = match rest.rsplit_once('@') {
            Some((a, b)) => (Some(a), b),
            None => (None, rest),
        };
        let password = auth_part
            .and_then(|a| a.split_once(':').map(|(_, p)| p).or(Some(a)))
            .filter(|p| !p.is_empty())
            .map(ToOwned::to_owned);

        let (host_port, db_part) = match host_db.split_once('/') {
            Some((hp, db)) => (hp, Some(db)),
            None => (host_db, None),
        };
        let (host, port) = match host_port.rsplit_once(':') {
            Some((h, p)) if !h.contains(']') || host_port.ends_with(']') => {
                let port: u16 = p
                    .parse()
                    .map_err(|_| RedisError::InvalidUrl(raw.into(), "invalid port"))?;
                (h.trim_matches(['[', ']']), port)
            }
            _ => (host_port.trim_matches(['[', ']']), 6379),
        };
        if host.is_empty() {
            return Err(RedisError::InvalidUrl(raw.into(), "missing host"));
        }

        let db = match db_part.filter(|s| !s.is_empty()) {
            None => 0,
            Some(s) => s
                .parse::<u8>()
                .ok()
                .filter(|&n| n <= 15)
                .ok_or_else(|| RedisError::InvalidUrl(raw.into(), "db must be 0..=15"))?,
        };

        Ok(Self {
            host: host.to_owned(),
            port,
            password,
            db,
        })
    }
}

/// Publishes pre-screened sanctions decisions to Redis using RESP2 pipelining.
#[derive(Debug, Clone)]
pub struct RedisPublisher {
    target: RedisTarget,
    timeout: Duration,
}

impl RedisPublisher {
    /// Creates a publisher targeting `redis_url` with per-operation `timeout`.
    pub fn from_url(redis_url: &str, timeout: Duration) -> Result<Self, RedisError> {
        Ok(Self {
            target: RedisTarget::parse(redis_url)?,
            timeout,
        })
    }

    /// Writes `(iban_hash, DirectoryRecord)` pairs to Redis with expiry `ttl_secs`.
    pub async fn publish_batch(
        &self,
        records: &[(String, DirectoryRecord)],
        ttl_secs: u64,
    ) -> Result<usize, RedisError> {
        if records.is_empty() {
            return Ok(0);
        }

        let fut = async {
            let stream = TcpStream::connect((self.target.host.as_str(), self.target.port))
                .await
                .map_err(|e| RedisError::Io(e.to_string()))?;
            let (read_half, mut write_half) = stream.into_split();
            let mut reader = BufReader::new(read_half);

            if let Some(pw) = self.target.password.as_deref() {
                write_resp_cmd(&mut write_half, &["AUTH", pw]).await?;
                expect_ok(&mut reader).await?;
            }
            if self.target.db > 0 {
                let db_str = self.target.db.to_string();
                write_resp_cmd(&mut write_half, &["SELECT", &db_str]).await?;
                expect_ok(&mut reader).await?;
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
            }

            Ok::<usize, RedisError>(records.len())
        };

        tokio::time::timeout(self.timeout, fut)
            .await
            .map_err(|_| RedisError::Timeout)?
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
        .read_line(&mut line)
        .await
        .map_err(|e| RedisError::Io(e.to_string()))?;
    if n == 0 {
        return Err(RedisError::Io("unexpected EOF from redis".into()));
    }
    if line.starts_with("+OK") {
        return Ok(());
    }
    Err(RedisError::Protocol(line.trim().to_owned()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::engine::SanctionsDecision;
    use tokio::{io::AsyncReadExt, net::TcpListener};
    use uuid::Uuid;

    #[test]
    fn parses_valid_and_invalid_redis_urls() {
        assert_eq!(
            RedisTarget::parse("redis://localhost").expect("default"),
            RedisTarget {
                host: "localhost".into(),
                port: 6379,
                password: None,
                db: 0,
            }
        );
        assert_eq!(
            RedisTarget::parse("redis://:secret@redis:26379/2").expect("full"),
            RedisTarget {
                host: "redis".into(),
                port: 26379,
                password: Some("secret".into()),
                db: 2,
            }
        );
        for bad in [
            "http://localhost:6379",
            "redis://:6379",
            "redis://localhost:badport",
            "redis://localhost:6379/99",
        ] {
            assert!(RedisTarget::parse(bad).is_err(), "{bad} must fail");
        }
    }

    #[tokio::test]
    async fn publishes_resp2_auth_select_and_set_with_ttl() {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");

        let server = tokio::spawn(async move {
            let (mut sock, _) = listener.accept().await.expect("accept");
            let mut captured = Vec::new();
            let mut buf = [0_u8; 4096];
            // Expect AUTH -> +OK, SELECT -> +OK, then 2 SET commands -> +OK +OK.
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

        let publisher =
            RedisPublisher::from_url(&format!("redis://:pw@{addr}/1"), Duration::from_secs(2))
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
        assert!(wire.contains("AUTH\r\n$2\r\npw\r\n"), "{wire}");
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
