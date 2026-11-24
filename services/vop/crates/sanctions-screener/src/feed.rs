//! Sanctions feed fetching with intraday ETag and SHA-256 change detection.
//!
//! Supports both offline XML files (`file://` or plain paths, using bounded
//! streaming reads) and `http://` endpoints (for local mirrors / TLS-terminating
//! egress proxies) with conditional `If-None-Match` (`304 Not Modified`)
//! semantics plus SHA-256 body deduplication. Unsupported URI schemes (such as
//! `ftp://` or unproxied `https://`) are rejected explicitly rather than
//! falling through to filesystem reads.

use crate::parser::MAX_XML_BYTES;
use http::{Request, StatusCode, Uri, header};
use http_body_util::{BodyExt, Empty, LengthLimitError, Limited};
use hyper::client::conn::http1;
use hyper_util::rt::TokioIo;
use sha2::{Digest, Sha256};
use std::{future::Future, path::PathBuf, pin::Pin, time::Duration};
use tokio::{io::AsyncReadExt, net::TcpStream, task::JoinHandle};

/// Result of checking a sanctions feed source against the last processed run.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum FeedOutcome {
    /// Upstream returned HTTP `304 Not Modified` or identical SHA-256 hash.
    NotModified,
    /// Fresh sanctions XML payload ready for parsing and portfolio screening.
    Fetched {
        /// Raw XML bytes.
        bytes: Vec<u8>,
        /// Upstream `ETag` header (empty for file sources).
        etag: String,
        /// Lowercase 64-character hex SHA-256 digest of `bytes`.
        sha256: String,
    },
}

/// Errors emitted when fetching a sanctions XML feed.
#[derive(Debug, thiserror::Error)]
pub enum FeedError {
    /// Invalid or unsupported feed URI.
    #[error("invalid feed URI {0:?}: {1}")]
    InvalidUri(String, String),
    /// Network or filesystem I/O failure.
    #[error("feed I/O error: {0}")]
    Io(String),
    /// Upstream returned a non-200/304 HTTP status.
    #[error("unexpected HTTP status {0} fetching sanctions feed")]
    HttpStatus(u16),
    /// Upstream exceeded the configured request timeout.
    #[error("timed out fetching sanctions feed")]
    Timeout,
    /// Response body exceeded [`MAX_XML_BYTES`].
    #[error("sanctions feed exceeded {MAX_XML_BYTES} byte limit")]
    BodyTooLarge,
}

/// Boxed future returned by [`FeedSource::fetch`].
pub type FeedFuture<'a> = Pin<Box<dyn Future<Output = Result<FeedOutcome, FeedError>> + Send + 'a>>;

/// Abstraction over a sanctions list source (file or HTTP).
pub trait FeedSource: Send + Sync {
    /// Human-readable source identifier recorded in `sanctions_runs.source_uri`.
    fn uri(&self) -> &str;

    /// Fetches the feed, returning [`FeedOutcome::NotModified`] when unchanged
    /// relative to `last_etag` / `last_sha256` (unless `force` is `true`).
    fn fetch<'a>(
        &'a self,
        last_etag: Option<&'a str>,
        last_sha256: Option<&'a str>,
        force: bool,
    ) -> FeedFuture<'a>;
}

/// Resolves a configured `SANCTIONS_FEED_URL` into a concrete [`FeedSource`].
///
/// Explicitly accepts `http://`, `file://`, or plain filesystem paths (no `://`
/// scheme), and rejects unsupported schemes (e.g. `https://` without an egress
/// TLS proxy, `ftp://`) with [`FeedError::InvalidUri`].
pub fn build_feed_source(raw: &str, timeout: Duration) -> Result<Box<dyn FeedSource>, FeedError> {
    let trimmed = raw.trim();
    if let Some(path) = trimmed.strip_prefix("file://") {
        if path.is_empty() {
            return Err(FeedError::InvalidUri(
                trimmed.into(),
                "empty file:// path".into(),
            ));
        }
        return Ok(Box::new(FileFeedSource::new(PathBuf::from(path))));
    }
    if trimmed.starts_with("http://") {
        return Ok(Box::new(HttpFeedSource::new(trimmed, timeout)?));
    }
    if trimmed.contains("://") {
        return Err(FeedError::InvalidUri(
            trimmed.into(),
            "unsupported URI scheme; use file://, a local path, or http:// (via TLS egress proxy for remote feeds)".into(),
        ));
    }
    Ok(Box::new(FileFeedSource::new(PathBuf::from(trimmed))))
}

/// Reads an offline EU sanctions XML file from disk using a bounded stream,
/// deduplicating by SHA-256.
#[derive(Debug, Clone)]
pub struct FileFeedSource {
    path: PathBuf,
    uri: String,
}

impl FileFeedSource {
    /// Creates a file-backed feed source for `path`.
    #[must_use]
    pub fn new(path: PathBuf) -> Self {
        let uri = format!("file://{}", path.display());
        Self { path, uri }
    }
}

impl FeedSource for FileFeedSource {
    fn uri(&self) -> &str {
        &self.uri
    }

    fn fetch<'a>(
        &'a self,
        _last_etag: Option<&'a str>,
        last_sha256: Option<&'a str>,
        force: bool,
    ) -> FeedFuture<'a> {
        let path = self.path.clone();
        let prev_hash = last_sha256.map(ToOwned::to_owned);
        Box::pin(async move {
            let file = tokio::fs::File::open(&path)
                .await
                .map_err(|e| FeedError::Io(e.to_string()))?;
            let mut bytes = Vec::new();
            let cap = u64::try_from(MAX_XML_BYTES)
                .unwrap_or(u64::MAX)
                .saturating_add(1);
            file.take(cap)
                .read_to_end(&mut bytes)
                .await
                .map_err(|e| FeedError::Io(e.to_string()))?;
            if bytes.len() > MAX_XML_BYTES {
                return Err(FeedError::BodyTooLarge);
            }
            let sha256 = sha256_hex(&bytes);
            if !force && prev_hash.as_deref() == Some(sha256.as_str()) {
                return Ok(FeedOutcome::NotModified);
            }
            Ok(FeedOutcome::Fetched {
                bytes,
                etag: String::new(),
                sha256,
            })
        })
    }
}

/// Fetches an EU sanctions XML feed over HTTP/1.1 with conditional
/// `If-None-Match` (`304 Not Modified`) and SHA-256 deduplication.
#[derive(Debug, Clone)]
pub struct HttpFeedSource {
    raw_uri: String,
    connect_host: String,
    host_header: String,
    port: u16,
    path_and_query: String,
    timeout: Duration,
}

impl HttpFeedSource {
    /// Parses an `http://host[:port]/path` URI (including IPv6 literals) and
    /// configures `timeout`.
    pub fn new(raw_uri: impl Into<String>, timeout: Duration) -> Result<Self, FeedError> {
        let raw_uri = raw_uri.into();
        let uri: Uri = raw_uri.parse().map_err(|e: http::uri::InvalidUri| {
            FeedError::InvalidUri(raw_uri.clone(), e.to_string())
        })?;
        if uri.scheme_str() != Some("http") {
            return Err(FeedError::InvalidUri(
                raw_uri,
                "only http:// URIs are supported by HttpFeedSource (use a TLS egress proxy or file:// path)".into(),
            ));
        }
        let uri_host = uri
            .host()
            .ok_or_else(|| FeedError::InvalidUri(raw_uri.clone(), "missing host".into()))?;
        let port = uri.port_u16().unwrap_or(80);
        // `http::Uri::host()` keeps brackets around IPv6 literals ("[::1]");
        // TcpStream::connect expects unbracketed host, while Host header keeps brackets.
        let connect_host = uri_host
            .strip_prefix('[')
            .and_then(|s| s.strip_suffix(']'))
            .unwrap_or(uri_host)
            .to_owned();
        let host_header = if port == 80 {
            uri_host.to_owned()
        } else {
            format!("{uri_host}:{port}")
        };
        let path_and_query = uri
            .path_and_query()
            .map_or_else(|| "/".to_owned(), |pq| pq.as_str().to_owned());
        Ok(Self {
            raw_uri,
            connect_host,
            host_header,
            port,
            path_and_query,
            timeout,
        })
    }
}

/// Ensures the background HTTP/1.1 connection driver is always aborted if the
/// request exits early (error, timeout, or cancellation).
struct AbortOnDrop(JoinHandle<()>);

impl Drop for AbortOnDrop {
    fn drop(&mut self) {
        self.0.abort();
    }
}

impl FeedSource for HttpFeedSource {
    fn uri(&self) -> &str {
        &self.raw_uri
    }

    fn fetch<'a>(
        &'a self,
        last_etag: Option<&'a str>,
        last_sha256: Option<&'a str>,
        force: bool,
    ) -> FeedFuture<'a> {
        let connect_host = self.connect_host.clone();
        let host_header = self.host_header.clone();
        let port = self.port;
        let path = self.path_and_query.clone();
        let timeout = self.timeout;
        let prev_etag = last_etag.filter(|s| !s.is_empty()).map(ToOwned::to_owned);
        let prev_hash = last_sha256.map(ToOwned::to_owned);

        Box::pin(async move {
            let fut = async move {
                let stream = TcpStream::connect((connect_host.as_str(), port))
                    .await
                    .map_err(|e| FeedError::Io(e.to_string()))?;
                let (mut sender, conn) = http1::handshake(TokioIo::new(stream))
                    .await
                    .map_err(|e| FeedError::Io(e.to_string()))?;
                let _conn_guard = AbortOnDrop(tokio::spawn(async move {
                    let _ = conn.await;
                }));

                let mut builder = Request::builder()
                    .method("GET")
                    .uri(&path)
                    .header(header::HOST, &host_header)
                    .header(header::ACCEPT, "application/xml, text/xml");
                if !force && let Some(etag) = prev_etag.as_deref() {
                    builder = builder.header(header::IF_NONE_MATCH, etag);
                }
                let req = builder
                    .body(Empty::<hyper::body::Bytes>::new())
                    .map_err(|e| FeedError::Io(e.to_string()))?;

                let resp = sender
                    .send_request(req)
                    .await
                    .map_err(|e| FeedError::Io(e.to_string()))?;
                let status = resp.status();

                if status == StatusCode::NOT_MODIFIED {
                    return Ok(FeedOutcome::NotModified);
                }
                if status != StatusCode::OK {
                    return Err(FeedError::HttpStatus(status.as_u16()));
                }

                let etag = resp
                    .headers()
                    .get(header::ETAG)
                    .and_then(|v| v.to_str().ok())
                    .map(str::trim)
                    .unwrap_or_default()
                    .to_owned();

                let limited = Limited::new(resp.into_body(), MAX_XML_BYTES);
                let bytes = limited
                    .collect()
                    .await
                    .map_err(|err| {
                        if err.downcast_ref::<LengthLimitError>().is_some() {
                            FeedError::BodyTooLarge
                        } else {
                            FeedError::Io(err.to_string())
                        }
                    })?
                    .to_bytes()
                    .to_vec();

                let sha256 = sha256_hex(&bytes);
                if !force && prev_hash.as_deref() == Some(sha256.as_str()) {
                    return Ok(FeedOutcome::NotModified);
                }
                Ok(FeedOutcome::Fetched {
                    bytes,
                    etag,
                    sha256,
                })
            };

            tokio::time::timeout(timeout, fut)
                .await
                .map_err(|_| FeedError::Timeout)?
        })
    }
}

/// Computes the lowercase 64-character hex SHA-256 digest of `data`.
#[must_use]
pub fn sha256_hex(data: &[u8]) -> String {
    let digest = Sha256::digest(data);
    let mut out = String::with_capacity(64);
    for b in digest {
        use std::fmt::Write as _;
        let _ = write!(&mut out, "{b:02x}");
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::parser::SAMPLE_EU_SANCTIONS_XML;
    use axum::{Router, http::HeaderMap, response::IntoResponse, routing::get};
    use tokio::net::TcpListener;

    #[test]
    fn build_feed_source_routes_valid_and_rejects_unsupported_schemes() {
        let f = build_feed_source("/tmp/sample.xml", Duration::from_secs(1)).expect("path");
        assert_eq!(f.uri(), "file:///tmp/sample.xml");
        let f2 = build_feed_source("file:///tmp/sample.xml", Duration::from_secs(1)).expect("file");
        assert_eq!(f2.uri(), "file:///tmp/sample.xml");
        let h =
            build_feed_source("http://[::1]:8080/eu.xml", Duration::from_secs(1)).expect("ipv6");
        assert_eq!(h.uri(), "http://[::1]:8080/eu.xml");

        for bad in [
            "https://ec.europa.eu/eu.xml",
            "ftp://example.com/a",
            "file://",
        ] {
            assert!(
                matches!(
                    build_feed_source(bad, Duration::from_secs(1)),
                    Err(FeedError::InvalidUri(..))
                ),
                "{bad} must fail"
            );
        }
    }

    #[tokio::test]
    async fn file_feed_fetches_deduplicates_by_sha256_and_supports_force() {
        let tmp = std::env::temp_dir().join("eci_sanctions_feed_test.xml");
        tokio::fs::write(&tmp, SAMPLE_EU_SANCTIONS_XML)
            .await
            .expect("write fixture");

        let src = FileFeedSource::new(tmp.clone());
        assert!(src.uri().starts_with("file://"));

        let first = src.fetch(None, None, false).await.expect("first fetch");
        let hash = match first {
            FeedOutcome::Fetched {
                bytes,
                etag,
                sha256,
            } => {
                assert_eq!(bytes, SAMPLE_EU_SANCTIONS_XML);
                assert!(etag.is_empty());
                assert_eq!(sha256.len(), 64);
                sha256
            }
            FeedOutcome::NotModified => panic!("expected fetched"),
        };

        // Unchanged hash returns NotModified unless force=true.
        assert_eq!(
            src.fetch(None, Some(&hash), false).await.expect("second"),
            FeedOutcome::NotModified
        );
        assert!(matches!(
            src.fetch(None, Some(&hash), true).await.expect("forced"),
            FeedOutcome::Fetched { .. }
        ));

        let _ = tokio::fs::remove_file(&tmp).await;
        assert!(matches!(
            src.fetch(None, None, false).await,
            Err(FeedError::Io(_))
        ));
    }

    #[tokio::test]
    async fn http_feed_handles_etag_304_sha256_dedup_errors_and_timeouts() {
        let app = Router::new()
            .route(
                "/eu-sanctions.xml",
                get(|headers: HeaderMap| async move {
                    if headers
                        .get(header::IF_NONE_MATCH)
                        .and_then(|v| v.to_str().ok())
                        == Some("\"v1\"")
                    {
                        return StatusCode::NOT_MODIFIED.into_response();
                    }
                    (
                        StatusCode::OK,
                        [(header::ETAG, "\"v1\"")],
                        SAMPLE_EU_SANCTIONS_XML,
                    )
                        .into_response()
                }),
            )
            .route("/fail", get(|| async { StatusCode::SERVICE_UNAVAILABLE }))
            .route(
                "/slow",
                get(|| async {
                    tokio::time::sleep(Duration::from_millis(120)).await;
                    StatusCode::OK
                }),
            );

        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let server = tokio::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });

        let src = HttpFeedSource::new(
            format!("http://{addr}/eu-sanctions.xml"),
            Duration::from_secs(2),
        )
        .expect("valid uri");
        assert!(src.uri().ends_with("/eu-sanctions.xml"));

        let fetched = src.fetch(None, None, false).await.expect("200 OK");
        let (etag, sha) = match fetched {
            FeedOutcome::Fetched { etag, sha256, .. } => (etag, sha256),
            FeedOutcome::NotModified => panic!("expected fetched"),
        };
        assert_eq!(etag, "\"v1\"");

        // Matching ETag returns 304 Not Modified.
        assert_eq!(
            src.fetch(Some(&etag), None, false).await.expect("304"),
            FeedOutcome::NotModified
        );
        // Same body SHA-256 without ETag also returns NotModified.
        assert_eq!(
            src.fetch(None, Some(&sha), false).await.expect("sha dedup"),
            FeedOutcome::NotModified
        );
        // Force refresh ignores ETag and hash.
        assert!(matches!(
            src.fetch(Some(&etag), Some(&sha), true)
                .await
                .expect("force"),
            FeedOutcome::Fetched { .. }
        ));

        // 503 status error.
        let fail_src = HttpFeedSource::new(format!("http://{addr}/fail"), Duration::from_secs(2))
            .expect("uri");
        assert!(matches!(
            fail_src.fetch(None, None, false).await,
            Err(FeedError::HttpStatus(503))
        ));

        // Timeout error.
        let slow_src =
            HttpFeedSource::new(format!("http://{addr}/slow"), Duration::from_millis(25))
                .expect("uri");
        assert!(matches!(
            slow_src.fetch(None, None, false).await,
            Err(FeedError::Timeout)
        ));

        // Invalid URIs rejected.
        assert!(HttpFeedSource::new("ftp://example.com/x", Duration::from_secs(1)).is_err());
        assert!(HttpFeedSource::new("not a uri", Duration::from_secs(1)).is_err());

        server.abort();
    }
}
