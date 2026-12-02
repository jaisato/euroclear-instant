//! OpenTelemetry W3C `traceparent` propagation, bounded OTLP/HTTP span export,
//! and Prometheus metrics (`GET /metrics`) for `vop-service`.

use http::{HeaderMap, Request, Uri};
use http_body_util::{BodyExt as _, Full};
use hyper::body::Bytes;
use hyper_util::rt::TokioIo;
use std::{
    fmt::Write as _,
    sync::atomic::{AtomicU64, Ordering},
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::{net::TcpStream, sync::mpsc};
use uuid::Uuid;
use vop_core::MatchOutcome;

const OTLP_EXPORT_TIMEOUT: Duration = Duration::from_secs(1);
const OTLP_QUEUE_CAPACITY: usize = 256;

/// Upper latency bounds (in seconds) for `euroclear_vop_service_duration_seconds`.
const DURATION_BUCKETS_SECS: [f64; 8] = [0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5];

/// Parsed W3C Trace Context for a single incoming request.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TraceContext {
    /// 32-hex-character W3C trace ID.
    pub trace_id: String,
    /// Optional 16-hex-character upstream parent span ID.
    pub parent_span_id: Option<String>,
    /// 16-hex-character span ID generated for this `vop-service` span.
    pub span_id: String,
    /// W3C trace flags byte (e.g., `"01"` for sampled).
    pub trace_flags: String,
}

impl TraceContext {
    /// Extracts a W3C `traceparent` from `headers` or creates a fresh root trace.
    #[must_use]
    pub fn from_headers(headers: &HeaderMap) -> Self {
        let span_id = random_span_id();
        if let Some(raw) = headers.get("traceparent").and_then(|v| v.to_str().ok())
            && let Some((trace_id, parent_span_id, trace_flags)) = parse_traceparent(raw)
        {
            return Self {
                trace_id,
                parent_span_id: Some(parent_span_id),
                span_id,
                trace_flags,
            };
        }
        Self {
            trace_id: random_trace_id(),
            parent_span_id: None,
            span_id,
            trace_flags: "01".into(),
        }
    }

    /// Formats this span as a W3C `traceparent` header value.
    #[must_use]
    pub fn to_header_value(&self) -> String {
        format!("00-{}-{}-{}", self.trace_id, self.span_id, self.trace_flags)
    }

    /// Returns `true` when the W3C sampled flag (LSB of `trace_flags`) is set.
    #[must_use]
    pub fn is_sampled(&self) -> bool {
        (u8::from_str_radix(&self.trace_flags, 16).unwrap_or(0) & 1) == 1
    }
}

/// Parses a W3C `traceparent` string (`00-<32hex>-<16hex>-<2hex>`), rejecting
/// invalid lengths, non-hex characters, and all-zero trace/parent IDs.
#[must_use]
pub fn parse_traceparent(raw: &str) -> Option<(String, String, String)> {
    let trimmed = raw.trim();
    let mut parts = trimmed.split('-');
    let version = parts.next()?;
    let trace_id = parts.next()?;
    let parent_id = parts.next()?;
    let flags = parts.next()?;
    if parts.next().is_some() {
        return None;
    }
    if version != "00" || trace_id.len() != 32 || parent_id.len() != 16 || flags.len() != 2 {
        return None;
    }
    if !is_lower_hex(trace_id) || !is_lower_hex(parent_id) || !is_lower_hex(flags) {
        return None;
    }
    if trace_id.bytes().all(|b| b == b'0') || parent_id.bytes().all(|b| b == b'0') {
        return None;
    }
    Some((trace_id.to_owned(), parent_id.to_owned(), flags.to_owned()))
}

fn is_lower_hex(s: &str) -> bool {
    s.bytes()
        .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn random_trace_id() -> String {
    format!("{:032x}", Uuid::new_v4().as_u128())
}

fn random_span_id() -> String {
    let bytes = Uuid::new_v4().into_bytes();
    let mut out = String::with_capacity(16);
    for b in &bytes[..8] {
        let _ = write!(out, "{b:02x}");
    }
    out
}

/// Lock-free Prometheus metrics registry for `vop-service`.
///
/// Uses `euroclear_vop_service_*` metric names so `payments-api` remains the
/// single authoritative emitter of `euroclear_vop_outcomes_total` and
/// `euroclear_vop_duration_seconds` (including caller-side fail-open degradations).
#[derive(Debug, Default)]
pub struct VopMetrics {
    mtch: AtomicU64,
    cmtc: AtomicU64,
    nmtc: AtomicU64,
    noap_normal: AtomicU64,
    noap_degraded: AtomicU64,
    duration_buckets: [AtomicU64; 9],
    duration_sum_us: AtomicU64,
}

impl VopMetrics {
    /// Records a completed VoP verification outcome and latency.
    pub fn record(&self, outcome: MatchOutcome, degraded: bool, latency_us: u64) {
        match (outcome, degraded) {
            (MatchOutcome::Match, _) => self.mtch.fetch_add(1, Ordering::Relaxed),
            (MatchOutcome::CloseMatch, _) => self.cmtc.fetch_add(1, Ordering::Relaxed),
            (MatchOutcome::NoMatch, _) => self.nmtc.fetch_add(1, Ordering::Relaxed),
            (MatchOutcome::NotPossible, false) => self.noap_normal.fetch_add(1, Ordering::Relaxed),
            (MatchOutcome::NotPossible, true) => self.noap_degraded.fetch_add(1, Ordering::Relaxed),
        };

        let secs = latency_us as f64 / 1_000_000.0;
        let idx = DURATION_BUCKETS_SECS
            .iter()
            .position(|&le| secs <= le)
            .unwrap_or(DURATION_BUCKETS_SECS.len());
        self.duration_buckets[idx].fetch_add(1, Ordering::Relaxed);
        self.duration_sum_us
            .fetch_add(latency_us, Ordering::Relaxed);
    }

    /// Renders metrics in Prometheus 0.0.4 text exposition format.
    #[must_use]
    pub fn render_prometheus(&self) -> String {
        let mut out = String::with_capacity(1024);
        out.push_str("# HELP euroclear_vop_service_checks_total Total EPC VoP checks handled by vop-service.\n");
        out.push_str("# TYPE euroclear_vop_service_checks_total counter\n");
        let _ = writeln!(
            out,
            "euroclear_vop_service_checks_total{{outcome=\"MTCH\",degraded=\"false\"}} {}",
            self.mtch.load(Ordering::Relaxed)
        );
        let _ = writeln!(
            out,
            "euroclear_vop_service_checks_total{{outcome=\"CMTC\",degraded=\"false\"}} {}",
            self.cmtc.load(Ordering::Relaxed)
        );
        let _ = writeln!(
            out,
            "euroclear_vop_service_checks_total{{outcome=\"NMTC\",degraded=\"false\"}} {}",
            self.nmtc.load(Ordering::Relaxed)
        );
        let _ = writeln!(
            out,
            "euroclear_vop_service_checks_total{{outcome=\"NOAP\",degraded=\"false\"}} {}",
            self.noap_normal.load(Ordering::Relaxed)
        );
        let _ = writeln!(
            out,
            "euroclear_vop_service_checks_total{{outcome=\"NOAP\",degraded=\"true\"}} {}",
            self.noap_degraded.load(Ordering::Relaxed)
        );

        out.push_str(
            "# HELP euroclear_vop_service_duration_seconds EPC VoP server-side verification duration in seconds.\n",
        );
        out.push_str("# TYPE euroclear_vop_service_duration_seconds histogram\n");
        let mut cumulative = 0_u64;
        for (i, le) in DURATION_BUCKETS_SECS.iter().enumerate() {
            cumulative += self.duration_buckets[i].load(Ordering::Relaxed);
            let _ = writeln!(
                out,
                "euroclear_vop_service_duration_seconds_bucket{{le=\"{le}\"}} {cumulative}"
            );
        }
        cumulative += self.duration_buckets[DURATION_BUCKETS_SECS.len()].load(Ordering::Relaxed);
        let _ = writeln!(
            out,
            "euroclear_vop_service_duration_seconds_bucket{{le=\"+Inf\"}} {cumulative}"
        );
        let sum_secs = self.duration_sum_us.load(Ordering::Relaxed) as f64 / 1_000_000.0;
        let _ = writeln!(
            out,
            "euroclear_vop_service_duration_seconds_sum {sum_secs:.6}"
        );
        let _ = writeln!(
            out,
            "euroclear_vop_service_duration_seconds_count {cumulative}"
        );
        out
    }
}

/// Validated OTLP/HTTP endpoint target components.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OtlpTarget {
    /// TCP `host:port` address (brackets preserved for IPv6).
    pub connect_addr: String,
    /// HTTP `Host` header value.
    pub host_header: String,
    /// Normalized request path ending in `/v1/traces`.
    pub traces_path: String,
}

/// Validates an OTLP/HTTP base endpoint (`http://host[:port][/base-path]`),
/// rejecting non-HTTP schemes, userinfo, queries, fragments, and missing hosts.
pub fn validate_otlp_endpoint(endpoint: &str) -> Result<OtlpTarget, String> {
    let trimmed = endpoint.trim();
    if trimmed.is_empty() || trimmed.contains('#') {
        return Err(format!("invalid OTLP endpoint: {endpoint}"));
    }
    let uri: Uri = trimmed
        .parse()
        .map_err(|e| format!("invalid OTLP endpoint {endpoint}: {e}"))?;
    if uri.scheme_str() != Some("http") {
        return Err(format!(
            "unsupported OTLP endpoint scheme (expected http://): {endpoint}"
        ));
    }
    if uri.query().is_some() {
        return Err(format!(
            "OTLP endpoint must not contain a query: {endpoint}"
        ));
    }
    let authority = uri
        .authority()
        .ok_or_else(|| format!("missing host in OTLP endpoint: {endpoint}"))?;
    if authority.as_str().contains('@') || authority.host().is_empty() {
        return Err(format!("invalid host in OTLP endpoint: {endpoint}"));
    }
    let host = authority.host();
    let (connect_addr, host_header) = match authority.port_u16() {
        Some(port) => {
            let hp = format!("{host}:{port}");
            (hp.clone(), hp)
        }
        None => (format!("{host}:80"), host.to_owned()),
    };
    let base_path = uri.path().trim_end_matches('/');
    let traces_path = if base_path.is_empty() {
        "/v1/traces".to_owned()
    } else {
        format!("{base_path}/v1/traces")
    };
    Ok(OtlpTarget {
        connect_addr,
        host_header,
        traces_path,
    })
}

/// Parameters for exporting a single completed VoP span via OTLP/HTTP JSON.
#[derive(Debug, Clone, Copy)]
pub struct SpanExport<'a> {
    /// Service name resource attribute.
    pub service_name: &'a str,
    /// Deployment environment resource attribute.
    pub environment: &'a str,
    /// Active W3C trace/span context.
    pub ctx: &'a TraceContext,
    /// Operation span name.
    pub span_name: &'a str,
    /// Span start timestamp (UNIX nanoseconds).
    pub start_ns: u128,
    /// Span end timestamp (UNIX nanoseconds).
    pub end_ns: u128,
    /// EPC VoP outcome code (`MTCH`, `CMTC`, `NMTC`, `NOAP`).
    pub outcome: &'a str,
    /// Whether the lookup degraded to `NOAP` via timeout/circuit-breaker.
    pub degraded: bool,
}

/// Owned span payload queued onto [`OtlpSpanExporter`].
#[derive(Debug, Clone)]
pub struct SpanExportOwned {
    /// Service name resource attribute.
    pub service_name: &'static str,
    /// Deployment environment resource attribute.
    pub environment: String,
    /// Active W3C trace/span context.
    pub ctx: TraceContext,
    /// Operation span name.
    pub span_name: &'static str,
    /// Span start timestamp (UNIX nanoseconds).
    pub start_ns: u128,
    /// Span end timestamp (UNIX nanoseconds).
    pub end_ns: u128,
    /// EPC VoP outcome code (`MTCH`, `CMTC`, `NMTC`, `NOAP`).
    pub outcome: String,
    /// Whether the lookup degraded to `NOAP` via timeout/circuit-breaker.
    pub degraded: bool,
}

/// Bounded asynchronous OTLP/HTTP span exporter backed by a single worker task.
/// Drops spans when full so collector slowness never causes unbounded task growth.
#[derive(Clone, Debug)]
pub struct OtlpSpanExporter {
    tx: mpsc::Sender<SpanExportOwned>,
}

impl OtlpSpanExporter {
    /// Spawns a single background exporter worker on the active Tokio runtime.
    /// Returns `None` if `endpoint` is invalid or no Tokio runtime is active.
    #[must_use]
    pub fn spawn(endpoint: String) -> Option<Self> {
        if validate_otlp_endpoint(&endpoint).is_err() {
            return None;
        }
        let handle = tokio::runtime::Handle::try_current().ok()?;
        let (tx, mut rx) = mpsc::channel::<SpanExportOwned>(OTLP_QUEUE_CAPACITY);
        handle.spawn(async move {
            while let Some(item) = rx.recv().await {
                if let Err(err) = export_span_otlp(
                    &endpoint,
                    SpanExport {
                        service_name: item.service_name,
                        environment: &item.environment,
                        ctx: &item.ctx,
                        span_name: item.span_name,
                        start_ns: item.start_ns,
                        end_ns: item.end_ns,
                        outcome: &item.outcome,
                        degraded: item.degraded,
                    },
                )
                .await
                {
                    tracing::debug!(%err, "otlp span export skipped");
                }
            }
        });
        Some(Self { tx })
    }

    /// Non-blocking enqueue of a sampled span; drops silently if the queue is full.
    pub fn enqueue(&self, span: SpanExportOwned) {
        if !span.ctx.is_sampled() {
            return;
        }
        let _ = self.tx.try_send(span);
    }
}

/// Best-effort export of a single completed span in OTLP/HTTP JSON format
/// (`POST <endpoint>/v1/traces`) over plain HTTP/1.1.
pub async fn export_span_otlp(endpoint: &str, span_export: SpanExport<'_>) -> Result<(), String> {
    if !span_export.ctx.is_sampled() {
        return Ok(());
    }
    let target = validate_otlp_endpoint(endpoint)?;
    let mut span = serde_json::json!({
        "traceId": span_export.ctx.trace_id,
        "spanId": span_export.ctx.span_id,
        "name": span_export.span_name,
        "kind": 2,
        "startTimeUnixNano": span_export.start_ns.to_string(),
        "endTimeUnixNano": span_export.end_ns.to_string(),
        "attributes": [
            { "key": "euroclear.vop.outcome", "value": { "stringValue": span_export.outcome } },
            { "key": "euroclear.vop.degraded", "value": { "boolValue": span_export.degraded } }
        ]
    });
    if let Some(parent) = &span_export.ctx.parent_span_id {
        span["parentSpanId"] = serde_json::Value::String(parent.clone());
    }

    let body = serde_json::json!({
        "resourceSpans": [{
            "resource": {
                "attributes": [
                    { "key": "service.name", "value": { "stringValue": span_export.service_name } },
                    { "key": "deployment.environment.name", "value": { "stringValue": span_export.environment } }
                ]
            },
            "scopeSpans": [{
                "scope": { "name": "euroclear-instant/vop-service" },
                "spans": [span]
            }]
        }]
    })
    .to_string();

    tokio::time::timeout(OTLP_EXPORT_TIMEOUT, async move {
        let stream = TcpStream::connect(&target.connect_addr)
            .await
            .map_err(|e| format!("otlp connect {}: {e}", target.connect_addr))?;
        let io = TokioIo::new(stream);
        let (mut sender, conn) = hyper::client::conn::http1::handshake(io)
            .await
            .map_err(|e| format!("otlp handshake: {e}"))?;
        tokio::spawn(async move {
            let _ = conn.await;
        });

        let req = Request::builder()
            .method("POST")
            .uri(&target.traces_path)
            .header("host", &target.host_header)
            .header("content-type", "application/json")
            .body(Full::new(Bytes::from(body)))
            .map_err(|e| format!("otlp build request: {e}"))?;

        let resp = sender
            .send_request(req)
            .await
            .map_err(|e| format!("otlp send: {e}"))?;
        let status = resp.status();
        let _ = resp.into_body().collect().await;
        if !status.is_success() {
            return Err(format!("otlp unexpected status {status}"));
        }
        Ok(())
    })
    .await
    .map_err(|_| "otlp export timed out".to_owned())?
}

/// Returns the current UNIX wall-clock timestamp in nanoseconds.
#[must_use]
pub fn unix_time_nanos() -> u128 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_nanos())
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::TcpListener;

    #[test]
    fn parses_valid_and_rejects_invalid_traceparent() {
        let valid = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
        let (tid, pid, flags) = parse_traceparent(valid).expect("valid traceparent");
        assert_eq!(tid, "4bf92f3577b34da6a3ce929d0e0e4736");
        assert_eq!(pid, "00f067aa0ba902b7");
        assert_eq!(flags, "01");

        for bad in [
            "",
            "01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
            "00-00000000000000000000000000000000-00f067aa0ba902b7-01",
            "00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
            "00-short-00f067aa0ba902b7-01",
            "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra",
            "00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01",
        ] {
            assert!(
                parse_traceparent(bad).is_none(),
                "expected reject for {bad}"
            );
        }
    }

    #[test]
    fn extracts_child_span_or_generates_root_trace() {
        let mut headers = HeaderMap::new();
        headers.insert(
            "traceparent",
            "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
                .parse()
                .expect("header"),
        );
        let child = TraceContext::from_headers(&headers);
        assert_eq!(child.trace_id, "4bf92f3577b34da6a3ce929d0e0e4736");
        assert_eq!(child.parent_span_id.as_deref(), Some("00f067aa0ba902b7"));
        assert_ne!(child.span_id, "00f067aa0ba902b7");
        assert!(child.is_sampled());
        assert!(parse_traceparent(&child.to_header_value()).is_some());

        let root = TraceContext::from_headers(&HeaderMap::new());
        assert!(root.parent_span_id.is_none());
        assert!(root.is_sampled());
        assert!(parse_traceparent(&root.to_header_value()).is_some());

        let mut unsampled_headers = HeaderMap::new();
        unsampled_headers.insert(
            "traceparent",
            "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"
                .parse()
                .expect("header"),
        );
        assert!(!TraceContext::from_headers(&unsampled_headers).is_sampled());
    }

    #[test]
    fn records_and_renders_prometheus_metrics() {
        let metrics = VopMetrics::default();
        metrics.record(MatchOutcome::Match, false, 1_500);
        metrics.record(MatchOutcome::CloseMatch, false, 6_000);
        metrics.record(MatchOutcome::NoMatch, false, 15_000);
        metrics.record(MatchOutcome::NotPossible, false, 500);
        metrics.record(MatchOutcome::NotPossible, true, 600_000);

        let text = metrics.render_prometheus();
        assert!(
            text.contains(
                "euroclear_vop_service_checks_total{outcome=\"MTCH\",degraded=\"false\"} 1"
            )
        );
        assert!(
            text.contains(
                "euroclear_vop_service_checks_total{outcome=\"CMTC\",degraded=\"false\"} 1"
            )
        );
        assert!(
            text.contains(
                "euroclear_vop_service_checks_total{outcome=\"NMTC\",degraded=\"false\"} 1"
            )
        );
        assert!(
            text.contains(
                "euroclear_vop_service_checks_total{outcome=\"NOAP\",degraded=\"false\"} 1"
            )
        );
        assert!(
            text.contains(
                "euroclear_vop_service_checks_total{outcome=\"NOAP\",degraded=\"true\"} 1"
            )
        );
        assert!(text.contains("euroclear_vop_service_duration_seconds_bucket{le=\"+Inf\"} 5"));
        assert!(text.contains("euroclear_vop_service_duration_seconds_count 5"));
    }

    #[tokio::test]
    async fn exports_otlp_span_over_http_and_validates_endpoint() {
        assert!(validate_otlp_endpoint("").is_err());
        assert!(validate_otlp_endpoint("https://unsupported:4318").is_err());
        assert!(validate_otlp_endpoint("http://").is_err());
        assert!(validate_otlp_endpoint("http://user:pass@otel-lgtm:4318").is_err());
        assert!(validate_otlp_endpoint("http://otel-lgtm:4318?k=v").is_err());
        assert!(validate_otlp_endpoint("http://otel-lgtm:4318#frag").is_err());

        let default_port = validate_otlp_endpoint("http://otel-lgtm").expect("default port");
        assert_eq!(default_port.connect_addr, "otel-lgtm:80");
        assert_eq!(default_port.host_header, "otel-lgtm");
        assert_eq!(default_port.traces_path, "/v1/traces");

        let ipv6_prefixed =
            validate_otlp_endpoint("http://[::1]:4318/otlp/").expect("ipv6 with prefix");
        assert_eq!(ipv6_prefixed.connect_addr, "[::1]:4318");
        assert_eq!(ipv6_prefixed.traces_path, "/otlp/v1/traces");

        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let server = tokio::spawn(async move {
            let (mut sock, _) = listener.accept().await.expect("accept");
            let mut buf = vec![0_u8; 4096];
            let n = sock.read(&mut buf).await.expect("read");
            let req = String::from_utf8_lossy(&buf[..n]).into_owned();
            let _ = sock
                .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
                .await;
            req
        });

        let ctx = TraceContext {
            trace_id: "4bf92f3577b34da6a3ce929d0e0e4736".into(),
            parent_span_id: Some("00f067aa0ba902b7".into()),
            span_id: "1122334455667788".into(),
            trace_flags: "01".into(),
        };
        let now = unix_time_nanos();
        export_span_otlp(
            &format!("http://{addr}"),
            SpanExport {
                service_name: "vop-service",
                environment: "test",
                ctx: &ctx,
                span_name: "vop.verify",
                start_ns: now,
                end_ns: now + 1000,
                outcome: "MTCH",
                degraded: false,
            },
        )
        .await
        .expect("otlp export");

        let raw_req = server.await.expect("join");
        assert!(raw_req.starts_with("POST /v1/traces HTTP/1.1"));
        assert!(raw_req.contains("4bf92f3577b34da6a3ce929d0e0e4736"));
        assert!(raw_req.contains("00f067aa0ba902b7"));

        // Unsampled traces are skipped without touching the network.
        let unsampled = TraceContext {
            trace_flags: "00".into(),
            ..ctx.clone()
        };
        export_span_otlp(
            "http://127.0.0.1:1",
            SpanExport {
                service_name: "vop-service",
                environment: "test",
                ctx: &unsampled,
                span_name: "vop.verify",
                start_ns: now,
                end_ns: now + 1000,
                outcome: "MTCH",
                degraded: false,
            },
        )
        .await
        .expect("unsampled skipped");

        assert!(OtlpSpanExporter::spawn("https://bad".into()).is_none());
        let exporter = OtlpSpanExporter::spawn("http://127.0.0.1:1".into()).expect("spawn");
        exporter.enqueue(SpanExportOwned {
            service_name: "vop-service",
            environment: "test".into(),
            ctx: unsampled,
            span_name: "vop.verify",
            start_ns: now,
            end_ns: now + 1000,
            outcome: "MTCH".into(),
            degraded: false,
        });
    }
}
