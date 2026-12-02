//! OpenTelemetry W3C `traceparent` propagation, OTLP/HTTP span export, and
//! Prometheus metrics (`GET /metrics`) for `vop-service`.

use http::{HeaderMap, Request};
use http_body_util::Full;
use hyper::body::Bytes;
use hyper_util::rt::TokioIo;
use std::{
    fmt::Write as _,
    sync::atomic::{AtomicU64, Ordering},
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::net::TcpStream;
use uuid::Uuid;
use vop_core::MatchOutcome;

const OTLP_EXPORT_TIMEOUT: Duration = Duration::from_secs(1);

/// Upper latency bounds (in seconds) for `euroclear_vop_duration_seconds`.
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
#[derive(Debug, Default)]
pub struct VopMetrics {
    mtch: AtomicU64,
    cmtc: AtomicU64,
    nmtc: AtomicU64,
    noap_normal: AtomicU64,
    noap_degraded: AtomicU64,
    duration_buckets: [AtomicU64; 9],
    duration_sum_us: AtomicU64,
    duration_count: AtomicU64,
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
        self.duration_count.fetch_add(1, Ordering::Relaxed);
    }

    /// Renders metrics in Prometheus 0.0.4 text exposition format.
    #[must_use]
    pub fn render_prometheus(&self) -> String {
        let mut out = String::with_capacity(1024);
        out.push_str("# HELP euroclear_vop_outcomes_total Total EPC VoP checks by outcome and degradation flag.\n");
        out.push_str("# TYPE euroclear_vop_outcomes_total counter\n");
        let _ = writeln!(
            out,
            "euroclear_vop_outcomes_total{{outcome=\"MTCH\",degraded=\"false\"}} {}",
            self.mtch.load(Ordering::Relaxed)
        );
        let _ = writeln!(
            out,
            "euroclear_vop_outcomes_total{{outcome=\"CMTC\",degraded=\"false\"}} {}",
            self.cmtc.load(Ordering::Relaxed)
        );
        let _ = writeln!(
            out,
            "euroclear_vop_outcomes_total{{outcome=\"NMTC\",degraded=\"false\"}} {}",
            self.nmtc.load(Ordering::Relaxed)
        );
        let _ = writeln!(
            out,
            "euroclear_vop_outcomes_total{{outcome=\"NOAP\",degraded=\"false\"}} {}",
            self.noap_normal.load(Ordering::Relaxed)
        );
        let _ = writeln!(
            out,
            "euroclear_vop_outcomes_total{{outcome=\"NOAP\",degraded=\"true\"}} {}",
            self.noap_degraded.load(Ordering::Relaxed)
        );

        out.push_str(
            "# HELP euroclear_vop_duration_seconds EPC VoP verification duration in seconds.\n",
        );
        out.push_str("# TYPE euroclear_vop_duration_seconds histogram\n");
        let mut cumulative = 0_u64;
        for (i, le) in DURATION_BUCKETS_SECS.iter().enumerate() {
            cumulative += self.duration_buckets[i].load(Ordering::Relaxed);
            let _ = writeln!(
                out,
                "euroclear_vop_duration_seconds_bucket{{le=\"{le}\"}} {cumulative}"
            );
        }
        cumulative += self.duration_buckets[DURATION_BUCKETS_SECS.len()].load(Ordering::Relaxed);
        let _ = writeln!(
            out,
            "euroclear_vop_duration_seconds_bucket{{le=\"+Inf\"}} {cumulative}"
        );
        let sum_secs = self.duration_sum_us.load(Ordering::Relaxed) as f64 / 1_000_000.0;
        let _ = writeln!(out, "euroclear_vop_duration_seconds_sum {sum_secs:.6}");
        let _ = writeln!(
            out,
            "euroclear_vop_duration_seconds_count {}",
            self.duration_count.load(Ordering::Relaxed)
        );
        out
    }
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

/// Best-effort export of a single completed span in OTLP/HTTP JSON format
/// (`POST <endpoint>/v1/traces`) over plain HTTP/1.1.
pub async fn export_span_otlp(endpoint: &str, span_export: SpanExport<'_>) -> Result<(), String> {
    let authority = parse_http_authority(endpoint)?;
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
        let stream = TcpStream::connect(&authority)
            .await
            .map_err(|e| format!("otlp connect {authority}: {e}"))?;
        let io = TokioIo::new(stream);
        let (mut sender, conn) = hyper::client::conn::http1::handshake(io)
            .await
            .map_err(|e| format!("otlp handshake: {e}"))?;
        tokio::spawn(async move {
            let _ = conn.await;
        });

        let req = Request::builder()
            .method("POST")
            .uri("/v1/traces")
            .header("host", &authority)
            .header("content-type", "application/json")
            .body(Full::new(Bytes::from(body)))
            .map_err(|e| format!("otlp build request: {e}"))?;

        let resp = sender
            .send_request(req)
            .await
            .map_err(|e| format!("otlp send: {e}"))?;
        if !resp.status().is_success() {
            return Err(format!("otlp unexpected status {}", resp.status()));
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

fn parse_http_authority(endpoint: &str) -> Result<String, String> {
    let trimmed = endpoint.trim().trim_end_matches('/');
    let rest = trimmed.strip_prefix("http://").ok_or_else(|| {
        format!("unsupported OTLP endpoint scheme (expected http://): {endpoint}")
    })?;
    let host_port = rest.split('/').next().unwrap_or("");
    if host_port.is_empty() {
        return Err(format!("missing host in OTLP endpoint: {endpoint}"));
    }
    if host_port.contains(':') {
        Ok(host_port.to_owned())
    } else {
        Ok(format!("{host_port}:80"))
    }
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
        assert!(parse_traceparent(&child.to_header_value()).is_some());

        let root = TraceContext::from_headers(&HeaderMap::new());
        assert!(root.parent_span_id.is_none());
        assert!(parse_traceparent(&root.to_header_value()).is_some());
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
            text.contains("euroclear_vop_outcomes_total{outcome=\"MTCH\",degraded=\"false\"} 1")
        );
        assert!(
            text.contains("euroclear_vop_outcomes_total{outcome=\"CMTC\",degraded=\"false\"} 1")
        );
        assert!(
            text.contains("euroclear_vop_outcomes_total{outcome=\"NMTC\",degraded=\"false\"} 1")
        );
        assert!(
            text.contains("euroclear_vop_outcomes_total{outcome=\"NOAP\",degraded=\"false\"} 1")
        );
        assert!(
            text.contains("euroclear_vop_outcomes_total{outcome=\"NOAP\",degraded=\"true\"} 1")
        );
        assert!(text.contains("euroclear_vop_duration_seconds_count 5"));
    }

    #[tokio::test]
    async fn exports_otlp_span_over_http_and_validates_endpoint() {
        assert!(parse_http_authority("https://unsupported:4318").is_err());
        assert!(parse_http_authority("http://").is_err());
        assert_eq!(
            parse_http_authority("http://otel-lgtm").expect("default port"),
            "otel-lgtm:80"
        );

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
    }
}
