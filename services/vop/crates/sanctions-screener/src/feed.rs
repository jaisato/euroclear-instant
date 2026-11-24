//! Sanctions feed fetching with intraday ETag and SHA-256 change detection.
//!
//! Supports both offline XML files (CI/air-gapped environments) and HTTP/1.1
//! endpoints with conditional `If-None-Match` (`304 Not Modified`) semantics
//! plus SHA-256 body deduplication.

use crate::parser::MAX_XML_BYTES;
use http::{Request, StatusCode, Uri, header};
use http_body_util::{BodyExt, Empty, Limited};
use hyper::client::conn::http1;
use hyper_util::rt::TokioIo;
use sha2::{Digest, Sha256};
use std::{future::Future, path::PathBuf, pin::Pin, time::Duration};
use tokio::net::TcpStream;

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

/// Reads an offline EU sanctions XML file from disk, deduplicating by SHA-256.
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
            let meta = tokio::fs::metadata(&path)
                .await
                .map_err(|e| FeedError::Io(e.to_string()))?;
            if usize::try_from(meta.len()).unwrap_or(usize::MAX) > MAX_XML_BYTES {
                return Err(FeedError::BodyTooLarge);
            }
            let bytes = tokio::fs::read(&path)
                .await
                .map_err(|e| FeedError::Io(e.to_string()))?;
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
    host: String,
    port: u16,
    path_and_query: String,
    timeout: Duration,
}

impl HttpFeedSource {
    /// Parses an `http://host[:port]/path` URI and configures `timeout`.
    pub fn new(raw_uri: impl Into<String>, timeout: Duration) -> Result<Self, FeedError> {
        let raw_uri = raw_uri.into();
        let uri: Uri = raw_uri.parse().map_err(|e: http::uri::InvalidUri| {
            FeedError::InvalidUri(raw_uri.clone(), e.to_string())
        })?;
        if uri.scheme_str() != Some("http") {
            return Err(FeedError::InvalidUri(
                raw_uri,
                "only http:// URIs are supported by HttpFeedSource (use a local mirror or file:// path)".into(),
            ));
        }
        let host = uri
            .host()
            .ok_or_else(|| FeedError::InvalidUri(raw_uri.clone(), "missing host".into()))?
            .to_owned();
        let port = uri.port_u16().unwrap_or(80);
        let path_and_query = uri
            .path_and_query()
            .map_or_else(|| "/".to_owned(), |pq| pq.as_str().to_owned());
        Ok(Self {
            raw_uri,
            host,
            port,
            path_and_query,
            timeout,
        })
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
        let host = self.host.clone();
        let port = self.port;
        let path = self.path_and_query.clone();
        let timeout = self.timeout;
        let prev_etag = last_etag.filter(|s| !s.is_empty()).map(ToOwned::to_owned);
        let prev_hash = last_sha256.map(ToOwned::to_owned);

        Box::pin(async move {
            let fut = async move {
                let stream = TcpStream::connect((host.as_str(), port))
                    .await
                    .map_err(|e| FeedError::Io(e.to_string()))?;
                let (mut sender, conn) = http1::handshake(TokioIo::new(stream))
                    .await
                    .map_err(|e| FeedError::Io(e.to_string()))?;
                let conn_task = tokio::spawn(async move {
                    let _ = conn.await;
                });

                let host_header = if port == 80 {
                    host.clone()
                } else {
                    format!("{host}:{port}")
                };
                let mut builder = Request::builder()
                    .method("GET")
                    .uri(&path)
                    .header(header::HOST, host_header)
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
                    conn_task.abort();
                    return Ok(FeedOutcome::NotModified);
                }
                if status != StatusCode::OK {
                    conn_task.abort();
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
                    .map_err(|_| FeedError::BodyTooLarge)?
                    .to_bytes()
                    .to_vec();
                conn_task.abort();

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
