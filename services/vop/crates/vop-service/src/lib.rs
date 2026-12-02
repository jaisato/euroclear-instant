//! HTTP service exposing EPC Verification of Payee (VoP) checks.
//!
//! The router is built by [`app`] / [`app_with_options`] and served by
//! [`serve`]; `main.rs` only wires process concerns (tracing, signals) so this
//! crate is fully testable.

pub mod circuit_breaker;
pub mod config;
pub mod directory;
pub mod telemetry;

use crate::{
    circuit_breaker::{CircuitBreakerConfig, CircuitError, CircuitState, PspCircuitRegistry},
    directory::{
        DirectoryError, PayeeDirectory, SimulatedDirectory, normalize_and_validate_bic,
        normalize_and_validate_iban, psp_routing_key,
    },
    telemetry::{SpanExport, TraceContext, VopMetrics, export_span_otlp, unix_time_nanos},
};
use axum::{
    Json, Router,
    extract::{DefaultBodyLimit, State, rejection::JsonRejection},
    http::{HeaderMap, HeaderValue, StatusCode, header},
    response::{IntoResponse, Response},
    routing::{get, post},
};
use serde::{Deserialize, Serialize};
use std::{
    future::Future,
    io,
    net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr},
    path::Path,
    sync::Arc,
    time::{Duration, Instant},
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::{TcpListener, TcpStream},
};
use tower_http::timeout::TimeoutLayer;
use tracing::Instrument as _;
use vop_core::{MatchOutcome, MatchingRules, PartyType, RulesError, match_payee};

/// Name reported in logs, traces and `/v1/info`.
pub const SERVICE_NAME: &str = "vop-service";
/// Upper bound for any single HTTP request.
pub const REQUEST_TIMEOUT: Duration = Duration::from_secs(10);
/// Maximum accepted JSON payload size for VoP verification requests.
pub const MAX_BODY_BYTES: usize = 16 * 1024;
/// Maximum Unicode character length accepted for `party_name` (ISO 20022 Max140Text).
const MAX_PARTY_NAME_CHARS: usize = 140;
/// Maximum UTF-8 byte length accepted for `party_name` (140 * 4 bytes).
const MAX_PARTY_NAME_BYTES: usize = 560;

/// Body returned by the health endpoints.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Health {
    /// `ok` when the service can take traffic.
    pub status: String,
}

/// Body returned by `GET /v1/info`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Info {
    /// Service name.
    pub service: String,
    /// Crate version.
    pub version: String,
    /// Deployment environment.
    pub environment: String,
    /// Active matching rules version.
    pub rules_version: String,
    /// VoP outcome codes supported by this engine.
    pub outcomes: Vec<String>,
}

/// Request body accepted by `POST /v1/vop/verify` (EPC VoP v1.1 style).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct VerifyRequest {
    /// Beneficiary IBAN (whitespace and case are normalised).
    pub iban: String,
    /// Payee name supplied by the payer.
    pub party_name: String,
    /// Natural person or legal entity (defaults to `natural_person`).
    #[serde(default = "default_party_type")]
    pub party_type: PartyType,
    /// Optional responding PSP BIC (ISO 9362 8 or 11 characters).
    #[serde(default)]
    pub bic: Option<String>,
}

const fn default_party_type() -> PartyType {
    PartyType::NaturalPerson
}

/// Response body returned by `POST /v1/vop/verify`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct VerifyResponse {
    /// EPC VoP outcome code (`MTCH`, `CMTC`, `NMTC`, `NOAP`).
    pub outcome: MatchOutcome,
    /// Actual account holder name; populated **only** when `outcome == CMTC`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub suggested_name: Option<String>,
    /// Machine-readable reason code (e.g. `MATCH`, `ACCOUNT_CLOSED`, `CIRCUIT_OPEN`).
    pub reason_code: String,
    /// `true` for `CMTC`, `NMTC` and `NOAP`: payer must acknowledge warning before paying.
    pub requires_acknowledgement: bool,
    /// `true` when the service degraded to `NOAP` because the responding PSP
    /// timed out, failed, or its circuit breaker was open.
    pub degraded: bool,
    /// Current state of the responding PSP's circuit breaker after this request.
    pub circuit_state: CircuitState,
    /// Similarity score in `0.0..=1.0`; omitted when no matching was performed (`NOAP`).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub score: Option<f64>,
    /// End-to-end verification latency in microseconds.
    pub latency_us: u64,
    /// Version of the matching rules applied.
    pub rules_version: String,
}

/// RFC 9457 Problem Details payload returned on `4xx` input errors.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Problem {
    /// Problem type URI.
    #[serde(rename = "type")]
    pub kind: String,
    /// Short human-readable summary.
    pub title: String,
    /// HTTP status code.
    pub status: u16,
    /// Stable machine-readable error code.
    pub code: String,
    /// Human-readable error detail.
    pub detail: String,
}

/// Error returned when loading custom matching rules from disk.
#[derive(Debug, thiserror::Error)]
pub enum LoadRulesError {
    /// Failed to read the TOML file from disk.
    #[error("read rules file: {0}")]
    Io(#[from] io::Error),
    /// Rules file failed parsing or invariant validation.
    #[error("invalid rules: {0}")]
    Rules(#[from] RulesError),
}

/// Loads [`MatchingRules`] from `path` if provided, or returns the embedded
/// default rules otherwise.
pub fn load_rules(path: Option<&Path>) -> Result<MatchingRules, LoadRulesError> {
    match path {
        None => Ok(MatchingRules::embedded_default()),
        Some(p) => {
            let content = std::fs::read_to_string(p)?;
            Ok(MatchingRules::from_toml(&content)?)
        }
    }
}

#[derive(Clone)]
struct AppState {
    environment: String,
    rules: Arc<MatchingRules>,
    directory: Arc<dyn PayeeDirectory>,
    circuits: PspCircuitRegistry,
    metrics: Arc<VopMetrics>,
    otlp_endpoint: Option<Arc<str>>,
}

/// Builds the HTTP router with default embedded rules, simulated European PSP
/// directory and default circuit breaker configuration.
pub fn app(environment: impl Into<String>) -> Router {
    app_with_options(
        environment,
        MatchingRules::embedded_default(),
        Arc::new(SimulatedDirectory::default()),
        CircuitBreakerConfig::default(),
    )
}

/// Builds the HTTP router with explicit matching rules, payee directory and
/// circuit breaker settings (used by both `main.rs` and integration tests).
pub fn app_with_options(
    environment: impl Into<String>,
    rules: MatchingRules,
    directory: Arc<dyn PayeeDirectory>,
    cb_cfg: CircuitBreakerConfig,
) -> Router {
    app_with_telemetry(environment, rules, directory, cb_cfg, None)
}

/// Builds the HTTP router with optional OTLP/HTTP trace export enabled.
pub fn app_with_telemetry(
    environment: impl Into<String>,
    rules: MatchingRules,
    directory: Arc<dyn PayeeDirectory>,
    cb_cfg: CircuitBreakerConfig,
    otlp_endpoint: Option<String>,
) -> Router {
    with_timeout(
        Router::new()
            .route("/livez", get(health))
            .route("/readyz", get(health))
            .route("/metrics", get(metrics))
            .route("/v1/info", get(info))
            .route("/v1/vop/verify", post(verify))
            .layer(DefaultBodyLimit::max(MAX_BODY_BYTES))
            .with_state(AppState {
                environment: environment.into(),
                rules: Arc::new(rules),
                directory,
                circuits: PspCircuitRegistry::new(cb_cfg),
                metrics: Arc::new(VopMetrics::default()),
                otlp_endpoint: otlp_endpoint.map(Arc::from),
            }),
        REQUEST_TIMEOUT,
    )
}

async fn metrics(State(state): State<AppState>) -> impl IntoResponse {
    (
        StatusCode::OK,
        [(
            header::CONTENT_TYPE,
            HeaderValue::from_static("text/plain; version=0.0.4; charset=utf-8"),
        )],
        state.metrics.render_prometheus(),
    )
}

/// Applies the request timeout layer; requests exceeding `timeout` get 408.
fn with_timeout(router: Router, timeout: Duration) -> Router {
    router.layer(TimeoutLayer::with_status_code(
        StatusCode::REQUEST_TIMEOUT,
        timeout,
    ))
}

async fn health() -> Json<Health> {
    Json(Health {
        status: "ok".into(),
    })
}

async fn info(State(state): State<AppState>) -> Json<Info> {
    Json(Info {
        service: SERVICE_NAME.into(),
        version: env!("CARGO_PKG_VERSION").into(),
        environment: state.environment,
        rules_version: state.rules.version.clone(),
        outcomes: MatchOutcome::ALL.iter().map(ToString::to_string).collect(),
    })
}

async fn verify(
    State(state): State<AppState>,
    headers: HeaderMap,
    payload: Result<Json<VerifyRequest>, JsonRejection>,
) -> Response {
    let trace_ctx = TraceContext::from_headers(&headers);
    let span = tracing::info_span!(
        "vop.verify",
        trace_id = %trace_ctx.trace_id,
        span_id = %trace_ctx.span_id,
    );
    verify_traced(state, trace_ctx, payload)
        .instrument(span)
        .await
}

async fn verify_traced(
    state: AppState,
    trace_ctx: TraceContext,
    payload: Result<Json<VerifyRequest>, JsonRejection>,
) -> Response {
    let started = Instant::now();
    let start_ns = unix_time_nanos();
    let Json(req) = match payload {
        Ok(json) => json,
        Err(rejection) => return json_rejection_problem(rejection),
    };

    let canonical_iban = match normalize_and_validate_iban(&req.iban) {
        Ok(iban) => iban,
        Err(err) => {
            return problem_response(
                StatusCode::UNPROCESSABLE_ENTITY,
                "invalid_iban",
                err.to_string(),
            );
        }
    };

    let party_name = req.party_name.trim();
    let char_count = party_name.chars().count();
    if char_count == 0
        || char_count > MAX_PARTY_NAME_CHARS
        || party_name.len() > MAX_PARTY_NAME_BYTES
    {
        return problem_response(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_party_name",
            format!("party_name must be 1..={MAX_PARTY_NAME_CHARS} characters"),
        );
    }

    let canonical_bic = match req.bic.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
        None => None,
        Some(raw) => match normalize_and_validate_bic(raw) {
            Ok(bic) => {
                if bic[4..6] != canonical_iban[0..2] {
                    return problem_response(
                        StatusCode::UNPROCESSABLE_ENTITY,
                        "bic_iban_country_mismatch",
                        "BIC country code must match IBAN country code".into(),
                    );
                }
                Some(bic)
            }
            Err(err) => {
                return problem_response(
                    StatusCode::UNPROCESSABLE_ENTITY,
                    "invalid_bic",
                    err.to_string(),
                );
            }
        },
    };

    let psp_key = psp_routing_key(&canonical_iban, canonical_bic.as_deref());
    let breaker = state.circuits.for_psp(&psp_key);

    let lookup_res = breaker
        .call(
            state
                .directory
                .lookup(&canonical_iban, canonical_bic.as_deref()),
            DirectoryError::trips_circuit,
        )
        .await;

    let circuit_state = breaker.state();
    let rules_version = state.rules.version.clone();

    let body = match lookup_res {
        Ok(entry) if req.party_type != entry.holder.party_type => VerifyResponse {
            // Never disclose holder name or similarity score across party-type mismatches.
            outcome: MatchOutcome::NoMatch,
            suggested_name: None,
            reason_code: "NO_MATCH".into(),
            requires_acknowledgement: MatchOutcome::NoMatch.requires_payer_acknowledgement(),
            degraded: false,
            circuit_state,
            score: None,
            latency_us: elapsed_us(started),
            rules_version,
        },
        Ok(entry) => {
            let result = match_payee(party_name, &entry.holder, &state.rules);
            let (reason_code, exposed_score) = match result.outcome {
                MatchOutcome::Match => ("MATCH", Some(result.score)),
                MatchOutcome::CloseMatch => ("CLOSE_MATCH", Some(result.score)),
                // Withhold continuous score on NMTC to prevent hill-climbing enumeration.
                MatchOutcome::NoMatch => ("NO_MATCH", None),
                MatchOutcome::NotPossible => ("NOT_POSSIBLE", None),
            };
            VerifyResponse {
                outcome: result.outcome,
                suggested_name: result.suggested_name,
                reason_code: reason_code.into(),
                requires_acknowledgement: result.outcome.requires_payer_acknowledgement(),
                degraded: false,
                circuit_state,
                score: exposed_score,
                latency_us: elapsed_us(started),
                rules_version,
            }
        }
        Err(CircuitError::Inner(DirectoryError::AccountNotFound)) => noap_response(
            "ACCOUNT_NOT_FOUND",
            false,
            circuit_state,
            elapsed_us(started),
            rules_version,
        ),
        Err(CircuitError::Inner(DirectoryError::AccountClosed)) => noap_response(
            "ACCOUNT_CLOSED",
            false,
            circuit_state,
            elapsed_us(started),
            rules_version,
        ),
        Err(CircuitError::Inner(DirectoryError::PspUnavailable(_))) => {
            tracing::warn!(psp = %psp_key, state = ?circuit_state, "responding PSP unavailable; degrading VoP to NOAP");
            noap_response(
                "PSP_UNAVAILABLE",
                true,
                circuit_state,
                elapsed_us(started),
                rules_version,
            )
        }
        Err(CircuitError::Timeout) => {
            tracing::warn!(psp = %psp_key, state = ?circuit_state, "responding PSP timed out; degrading VoP to NOAP");
            noap_response(
                "PSP_TIMEOUT",
                true,
                circuit_state,
                elapsed_us(started),
                rules_version,
            )
        }
        Err(CircuitError::Open) => {
            tracing::warn!(psp = %psp_key, "circuit breaker open; short-circuiting VoP to NOAP");
            noap_response(
                "CIRCUIT_OPEN",
                true,
                circuit_state,
                elapsed_us(started),
                rules_version,
            )
        }
    };

    state
        .metrics
        .record(body.outcome, body.degraded, body.latency_us);

    if let Some(endpoint) = state.otlp_endpoint.clone() {
        let end_ns = unix_time_nanos();
        let env = state.environment.clone();
        let outcome_str = body.outcome.to_string();
        let degraded = body.degraded;
        let export_ctx = trace_ctx.clone();
        tokio::spawn(async move {
            if let Err(err) = export_span_otlp(
                &endpoint,
                SpanExport {
                    service_name: SERVICE_NAME,
                    environment: &env,
                    ctx: &export_ctx,
                    span_name: "vop.verify",
                    start_ns,
                    end_ns,
                    outcome: &outcome_str,
                    degraded,
                },
            )
            .await
            {
                tracing::debug!(%err, "otlp span export skipped");
            }
        });
    }

    let mut resp = (
        StatusCode::OK,
        [(header::CACHE_CONTROL, HeaderValue::from_static("no-store"))],
        Json(body),
    )
        .into_response();
    if let Ok(tp_val) = HeaderValue::from_str(&trace_ctx.to_header_value()) {
        resp.headers_mut()
            .insert(header::HeaderName::from_static("traceparent"), tp_val);
    }
    resp
}

fn noap_response(
    reason_code: &str,
    degraded: bool,
    circuit_state: CircuitState,
    latency_us: u64,
    rules_version: String,
) -> VerifyResponse {
    VerifyResponse {
        outcome: MatchOutcome::NotPossible,
        suggested_name: None,
        reason_code: reason_code.into(),
        requires_acknowledgement: MatchOutcome::NotPossible.requires_payer_acknowledgement(),
        degraded,
        circuit_state,
        score: None,
        latency_us,
        rules_version,
    }
}

fn elapsed_us(started: Instant) -> u64 {
    u64::try_from(started.elapsed().as_micros()).unwrap_or(u64::MAX)
}

fn json_rejection_problem(rejection: JsonRejection) -> Response {
    match rejection {
        JsonRejection::JsonSyntaxError(_) => problem_response(
            StatusCode::BAD_REQUEST,
            "invalid_json",
            "malformed JSON request body".into(),
        ),
        JsonRejection::JsonDataError(_) => problem_response(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_payload",
            "missing required field, unknown field, or invalid field value".into(),
        ),
        JsonRejection::MissingJsonContentType(_) => problem_response(
            StatusCode::UNSUPPORTED_MEDIA_TYPE,
            "unsupported_media_type",
            "Content-Type must be application/json".into(),
        ),
        JsonRejection::BytesRejection(err) if err.status() == StatusCode::PAYLOAD_TOO_LARGE => {
            problem_response(
                StatusCode::PAYLOAD_TOO_LARGE,
                "payload_too_large",
                format!("request body exceeds {MAX_BODY_BYTES} byte limit"),
            )
        }
        _ => problem_response(
            StatusCode::BAD_REQUEST,
            "invalid_json",
            "invalid JSON request body".into(),
        ),
    }
}

fn problem_response(status: StatusCode, code: &str, detail: String) -> Response {
    let body = Problem {
        kind: format!("https://euroclear-instant.jasato.com/problems/{code}"),
        title: status.canonical_reason().unwrap_or("Error").into(),
        status: status.as_u16(),
        code: code.into(),
        detail,
    };
    (
        status,
        [
            (
                header::CONTENT_TYPE,
                HeaderValue::from_static("application/problem+json"),
            ),
            (header::CACHE_CONTROL, HeaderValue::from_static("no-store")),
        ],
        Json(body),
    )
        .into_response()
}

/// Serves `router` on `listener` until `shutdown` resolves, then drains
/// in-flight requests for at most `grace`. Returns `TimedOut` when the
/// deadline is exceeded so the process can exit instead of hanging.
pub async fn serve(
    listener: TcpListener,
    router: Router,
    shutdown: impl Future<Output = ()> + Send + 'static,
    grace: Duration,
) -> io::Result<()> {
    let (started_tx, started_rx) = tokio::sync::oneshot::channel::<()>();
    let signal = async move {
        shutdown.await;
        let _ = started_tx.send(());
    };
    let server = axum::serve(listener, router)
        .with_graceful_shutdown(signal)
        .into_future();
    tokio::pin!(server);

    tokio::select! {
        result = &mut server => return result,
        Ok(()) = started_rx => {}
    }

    tokio::time::timeout(grace, server)
        .await
        .unwrap_or_else(|_| {
            Err(io::Error::new(
                io::ErrorKind::TimedOut,
                "graceful shutdown deadline exceeded",
            ))
        })
}

/// Probes `GET path` on `addr` over plain HTTP/1.1 and succeeds only on a
/// 2xx status. Used by the `healthcheck` subcommand, since the distroless
/// runtime image has no shell or curl.
pub async fn probe(addr: SocketAddr, path: &str, timeout: Duration) -> io::Result<()> {
    let attempt = async {
        let mut stream = TcpStream::connect(addr).await?;
        let request =
            format!("GET {path} HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n");
        stream.write_all(request.as_bytes()).await?;
        let mut head = [0_u8; 12];
        stream.read_exact(&mut head).await?;
        Ok::<_, io::Error>(head)
    };
    let head = tokio::time::timeout(timeout, attempt)
        .await
        .map_err(|_| io::Error::new(io::ErrorKind::TimedOut, "healthcheck timed out"))??;

    // Expect an HTTP/1.x status line: "HTTP/1.1 200".
    let is_http1 = head.starts_with(b"HTTP/1.") && head[8] == b' ';
    let status = &head[9..12];
    let is_2xx = status[0] == b'2' && status[1].is_ascii_digit() && status[2].is_ascii_digit();
    if is_http1 && is_2xx {
        Ok(())
    } else if is_http1 {
        Err(io::Error::other(format!(
            "healthcheck got HTTP {}",
            String::from_utf8_lossy(status)
        )))
    } else {
        Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "healthcheck got non-HTTP response",
        ))
    }
}

/// Address the healthcheck should target: maps wildcard binds (`0.0.0.0`,
/// `[::]`) to the matching loopback address and keeps explicit bind IPs.
#[must_use]
pub fn healthcheck_addr(listen_addr: SocketAddr) -> SocketAddr {
    let ip = match listen_addr.ip() {
        IpAddr::V4(v4) if v4.is_unspecified() => IpAddr::V4(Ipv4Addr::LOCALHOST),
        IpAddr::V6(v6) if v6.is_unspecified() => IpAddr::V6(Ipv6Addr::LOCALHOST),
        explicit => explicit,
    };
    SocketAddr::new(ip, listen_addr.port())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::directory::{FAULT_SLOW_BIC, FAULT_UNAVAILABLE_BIC, FAULT_UNAVAILABLE_IBAN};
    use axum::{body::Body, http::Request};
    use http_body_util::BodyExt;
    use tower::ServiceExt;

    async fn get_json<T: serde::de::DeserializeOwned>(path: &str) -> (StatusCode, T) {
        let response = app("test")
            .oneshot(Request::get(path).body(Body::empty()).expect("request"))
            .await
            .expect("response");
        let status = response.status();
        let bytes = response
            .into_body()
            .collect()
            .await
            .expect("body")
            .to_bytes();
        (status, serde_json::from_slice(&bytes).expect("json"))
    }

    async fn post_verify<T: serde::de::DeserializeOwned>(
        router: &Router,
        payload: &str,
    ) -> (StatusCode, T) {
        let response = router
            .clone()
            .oneshot(
                Request::post("/v1/vop/verify")
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from(payload.to_owned()))
                    .expect("request"),
            )
            .await
            .expect("response");
        let status = response.status();
        assert_eq!(
            response.headers().get(header::CACHE_CONTROL),
            Some(&HeaderValue::from_static("no-store"))
        );
        let bytes = response
            .into_body()
            .collect()
            .await
            .expect("body")
            .to_bytes();
        (status, serde_json::from_slice(&bytes).expect("json"))
    }

    async fn raw_get(addr: std::net::SocketAddr, path: &str) -> String {
        let mut stream = tokio::net::TcpStream::connect(addr).await.expect("connect");
        stream
            .write_all(
                format!("GET {path} HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
                    .as_bytes(),
            )
            .await
            .expect("write");
        let mut response = String::new();
        stream.read_to_string(&mut response).await.expect("read");
        response
    }

    fn slow_router(delay: Duration) -> Router {
        Router::new().route(
            "/slow",
            get(move || async move {
                tokio::time::sleep(delay).await;
                "done"
            }),
        )
    }

    #[tokio::test]
    async fn health_endpoints_report_ok() {
        for path in ["/livez", "/readyz"] {
            let (status, body): (_, Health) = get_json(path).await;
            assert_eq!(status, StatusCode::OK);
            assert_eq!(body.status, "ok");
        }
    }

    #[tokio::test]
    async fn info_lists_service_metadata_and_outcomes() {
        let (status, body): (_, Info) = get_json("/v1/info").await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(body.service, SERVICE_NAME);
        assert_eq!(body.environment, "test");
        assert_eq!(body.version, env!("CARGO_PKG_VERSION"));
        assert!(!body.rules_version.is_empty());
        assert_eq!(body.outcomes, vec!["MTCH", "CMTC", "NMTC", "NOAP"]);
    }

    #[tokio::test]
    async fn verify_returns_mtch_cmtc_nmtc_and_domain_noap() {
        let router = app("test");

        // Exact match (with diacritics folded & spaced IBAN).
        let (status, res): (_, VerifyResponse) = post_verify(
            &router,
            r#"{"iban":"es79 2100 0813 6101 2345 6789","party_name":"Maria Garcia Lopez"}"#,
        )
        .await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(res.outcome, MatchOutcome::Match);
        assert_eq!(res.reason_code, "MATCH");
        assert!(!res.requires_acknowledgement);
        assert!(!res.degraded);
        assert_eq!(res.suggested_name, None);
        assert!(res.score.expect("score") >= 0.95);

        // Close match (omitted second surname) returns actual holder name.
        let (status, res): (_, VerifyResponse) = post_verify(
            &router,
            r#"{"iban":"ES7921000813610123456789","party_name":"Maria Garcia","party_type":"natural_person"}"#,
        )
        .await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(res.outcome, MatchOutcome::CloseMatch);
        assert_eq!(res.reason_code, "CLOSE_MATCH");
        assert!(res.requires_acknowledgement);
        assert_eq!(res.suggested_name.as_deref(), Some("María García López"));

        // Trading name matches legal entity.
        let (status, res): (_, VerifyResponse) = post_verify(
            &router,
            r#"{"iban":"ES9121000418450200051332","party_name":"Inditex","party_type":"legal_entity"}"#,
        )
        .await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(res.outcome, MatchOutcome::Match);

        // No match never leaks holder name or similarity score.
        let (status, res): (_, VerifyResponse) = post_verify(
            &router,
            r#"{"iban":"ES7921000813610123456789","party_name":"Pedro Sanchez Ruiz"}"#,
        )
        .await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(res.outcome, MatchOutcome::NoMatch);
        assert_eq!(res.reason_code, "NO_MATCH");
        assert!(res.requires_acknowledgement);
        assert_eq!(res.suggested_name, None);
        assert_eq!(res.score, None);

        // Party-type mismatches return NMTC without disclosing holder name or score.
        let (status, res): (_, VerifyResponse) = post_verify(
            &router,
            r#"{"iban":"ES7921000813610123456789","party_name":"Maria Garcia","party_type":"legal_entity"}"#,
        )
        .await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(res.outcome, MatchOutcome::NoMatch);
        assert_eq!(res.suggested_name, None);
        assert_eq!(res.score, None);

        let (status, res): (_, VerifyResponse) = post_verify(
            &router,
            r#"{"iban":"ES9121000418450200051332","party_name":"Inditex","party_type":"natural_person"}"#,
        )
        .await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(res.outcome, MatchOutcome::NoMatch);
        assert_eq!(res.suggested_name, None);
        assert_eq!(res.score, None);

        // Closed account returns non-degraded NOAP (does not trip breaker).
        let (status, res): (_, VerifyResponse) = post_verify(
            &router,
            r#"{"iban":"ES6621000418401234567891","party_name":"Carlos Ruiz Moreno"}"#,
        )
        .await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(res.outcome, MatchOutcome::NotPossible);
        assert_eq!(res.reason_code, "ACCOUNT_CLOSED");
        assert!(!res.degraded);
        assert_eq!(res.circuit_state, CircuitState::Closed);
        assert_eq!(res.score, None);

        // Unknown IBAN returns non-degraded NOAP.
        let (status, res): (_, VerifyResponse) = post_verify(
            &router,
            r#"{"iban":"PT50000201231234567890154","party_name":"Unknown Payee"}"#,
        )
        .await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(res.outcome, MatchOutcome::NotPossible);
        assert_eq!(res.reason_code, "ACCOUNT_NOT_FOUND");
        assert!(!res.degraded);
    }

    #[tokio::test]
    async fn verify_degrades_to_noap_on_psp_outage_timeout_and_open_circuit() {
        let router = app_with_options(
            "test",
            MatchingRules::embedded_default(),
            Arc::new(SimulatedDirectory::seeded(Duration::from_millis(120))),
            CircuitBreakerConfig {
                failure_threshold: 2,
                open_cooldown: Duration::from_secs(30),
                half_open_max_probes: 1,
                call_timeout: Duration::from_millis(30),
            },
        );

        let down_payload = format!(
            r#"{{"iban":"{FAULT_UNAVAILABLE_IBAN}","party_name":"Hans Weber","bic":"{FAULT_UNAVAILABLE_BIC}"}}"#
        );
        // 1st failure: PSP_UNAVAILABLE, circuit still Closed.
        let (status, r1): (_, VerifyResponse) = post_verify(&router, &down_payload).await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(r1.outcome, MatchOutcome::NotPossible);
        assert_eq!(r1.reason_code, "PSP_UNAVAILABLE");
        assert!(r1.degraded);
        assert_eq!(r1.circuit_state, CircuitState::Closed);

        // 2nd failure trips the circuit Open.
        let (_, r2): (_, VerifyResponse) = post_verify(&router, &down_payload).await;
        assert_eq!(r2.outcome, MatchOutcome::NotPossible);
        assert_eq!(r2.reason_code, "PSP_UNAVAILABLE");
        assert_eq!(r2.circuit_state, CircuitState::Open);

        // 3rd call short-circuits immediately with CIRCUIT_OPEN.
        let (_, r3): (_, VerifyResponse) = post_verify(&router, &down_payload).await;
        assert_eq!(r3.outcome, MatchOutcome::NotPossible);
        assert_eq!(r3.reason_code, "CIRCUIT_OPEN");
        assert!(r3.degraded);
        assert_eq!(r3.circuit_state, CircuitState::Open);

        // Slow PSP breaches call_timeout -> degraded NOAP with PSP_TIMEOUT.
        let slow_payload = format!(
            r#"{{"iban":"FR7630006000011234567890189","party_name":"SG Tech","party_type":"legal_entity","bic":"{FAULT_SLOW_BIC}"}}"#
        );
        let (_, slow_res): (_, VerifyResponse) = post_verify(&router, &slow_payload).await;
        assert_eq!(slow_res.outcome, MatchOutcome::NotPossible);
        assert_eq!(slow_res.reason_code, "PSP_TIMEOUT");
        assert!(slow_res.degraded);

        // Healthy PSP remains completely unaffected by the tripped breakers.
        let (_, ok_res): (_, VerifyResponse) = post_verify(
            &router,
            r#"{"iban":"ES7921000813610123456789","party_name":"Maria Garcia Lopez","bic":"CAIXESBBXXX"}"#,
        )
        .await;
        assert_eq!(ok_res.outcome, MatchOutcome::Match);
        assert_eq!(ok_res.circuit_state, CircuitState::Closed);
    }

    #[tokio::test]
    async fn verify_validates_inputs_and_returns_problem_json() {
        let router = app("test");

        let post_raw = |content_type: Option<&'static str>, body: String| {
            let router = router.clone();
            async move {
                let mut builder = Request::post("/v1/vop/verify");
                if let Some(ct) = content_type {
                    builder = builder.header(header::CONTENT_TYPE, ct);
                }
                let response = router
                    .oneshot(builder.body(Body::from(body)).expect("request"))
                    .await
                    .expect("response");
                let status = response.status();
                assert_eq!(
                    response.headers().get(header::CONTENT_TYPE),
                    Some(&HeaderValue::from_static("application/problem+json"))
                );
                assert_eq!(
                    response.headers().get(header::CACHE_CONTROL),
                    Some(&HeaderValue::from_static("no-store"))
                );
                let bytes = response
                    .into_body()
                    .collect()
                    .await
                    .expect("body")
                    .to_bytes();
                let prob: Problem = serde_json::from_slice(&bytes).expect("problem json");
                (status, prob)
            }
        };

        let cases: Vec<(Option<&'static str>, String, StatusCode, &str)> = vec![
            (
                Some("application/json"),
                r#"{"iban":"INVALID","party_name":"Maria Garcia"}"#.into(),
                StatusCode::UNPROCESSABLE_ENTITY,
                "invalid_iban",
            ),
            (
                Some("application/json"),
                r#"{"iban":"ES7921000813610123456789","party_name":"   "}"#.into(),
                StatusCode::UNPROCESSABLE_ENTITY,
                "invalid_party_name",
            ),
            (
                Some("application/json"),
                format!(
                    r#"{{"iban":"ES7921000813610123456789","party_name":"{}"}}"#,
                    "á".repeat(141)
                ),
                StatusCode::UNPROCESSABLE_ENTITY,
                "invalid_party_name",
            ),
            (
                Some("application/json"),
                r#"{"iban":"ES7921000813610123456789","party_name":"Maria Garcia","bic":"BAD!"}"#
                    .into(),
                StatusCode::UNPROCESSABLE_ENTITY,
                "invalid_bic",
            ),
            (
                Some("application/json"),
                r#"{"iban":"DE44500105175407324931","party_name":"Hans","bic":"CAIXESBBXXX"}"#
                    .into(),
                StatusCode::UNPROCESSABLE_ENTITY,
                "bic_iban_country_mismatch",
            ),
            (
                Some("application/json"),
                r#"{"iban":"ES7921000813610123456789","party_name":"Maria","unknown":1}"#.into(),
                StatusCode::UNPROCESSABLE_ENTITY,
                "invalid_payload",
            ),
            (
                Some("application/json"),
                r#"{"iban":"ES7921000813610123456789","party_name":"Maria","party_type":"bot"}"#
                    .into(),
                StatusCode::UNPROCESSABLE_ENTITY,
                "invalid_payload",
            ),
            (
                Some("application/json"),
                "{bad json".into(),
                StatusCode::BAD_REQUEST,
                "invalid_json",
            ),
            (
                None,
                r#"{"iban":"ES7921000813610123456789","party_name":"Maria"}"#.into(),
                StatusCode::UNSUPPORTED_MEDIA_TYPE,
                "unsupported_media_type",
            ),
            (
                Some("application/json"),
                format!(
                    r#"{{"iban":"ES7921000813610123456789","party_name":"{}"}}"#,
                    "A".repeat(MAX_BODY_BYTES + 100)
                ),
                StatusCode::PAYLOAD_TOO_LARGE,
                "payload_too_large",
            ),
        ];

        for (ct, body, want_status, want_code) in cases {
            let (status, prob) = post_raw(ct, body).await;
            assert_eq!(status, want_status, "code={want_code}");
            assert_eq!(prob.code, want_code);
        }
    }

    #[test]
    fn load_rules_handles_default_valid_file_and_errors() {
        let default = load_rules(None).expect("embedded default");
        assert!(!default.version.is_empty());

        let missing = load_rules(Some(Path::new("/nonexistent/vop-rules.toml")))
            .expect_err("missing path must fail");
        assert!(matches!(missing, LoadRulesError::Io(_)));

        let tmp = std::env::temp_dir().join("eci_vop_rules_test.toml");
        std::fs::write(&tmp, "not valid toml = [").expect("write bad toml");
        let bad = load_rules(Some(&tmp)).expect_err("bad toml");
        assert!(matches!(bad, LoadRulesError::Rules(_)));

        let valid_toml = include_str!("../../../vop-rules.toml");
        std::fs::write(&tmp, valid_toml).expect("write valid toml");
        let loaded = load_rules(Some(&tmp)).expect("valid file");
        assert_eq!(loaded.version, default.version);
        let _ = std::fs::remove_file(&tmp);
    }

    #[tokio::test]
    async fn slow_requests_time_out_with_408() {
        let router = with_timeout(
            slow_router(Duration::from_secs(5)),
            Duration::from_millis(20),
        );
        let response = router
            .oneshot(Request::get("/slow").body(Body::empty()).expect("request"))
            .await
            .expect("response");
        assert_eq!(response.status(), StatusCode::REQUEST_TIMEOUT);
    }

    #[tokio::test]
    async fn serve_handles_requests_and_shuts_down_gracefully() {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let (tx, rx) = tokio::sync::oneshot::channel::<()>();
        let server = tokio::spawn(serve(
            listener,
            app("test"),
            async {
                let _ = rx.await;
            },
            Duration::from_secs(1),
        ));

        let response = raw_get(addr, "/livez").await;
        assert!(response.starts_with("HTTP/1.1 200 OK"), "{response}");
        assert!(response.ends_with("{\"status\":\"ok\"}"), "{response}");

        tx.send(()).expect("signal shutdown");
        server.await.expect("join").expect("serve result");
    }

    #[tokio::test]
    async fn serve_gives_up_when_drain_exceeds_grace_period() {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let (tx, rx) = tokio::sync::oneshot::channel::<()>();
        let server = tokio::spawn(serve(
            listener,
            slow_router(Duration::from_secs(30)),
            async {
                let _ = rx.await;
            },
            Duration::from_millis(50),
        ));

        // Keep a request in flight so draining cannot complete.
        let in_flight = tokio::spawn(async move { raw_get(addr, "/slow").await });
        tokio::time::sleep(Duration::from_millis(50)).await;
        tx.send(()).expect("signal shutdown");

        let err = server
            .await
            .expect("join")
            .expect_err("must time out draining");
        assert_eq!(err.kind(), io::ErrorKind::TimedOut);
        in_flight.abort();
    }

    async fn spawn(router: Router) -> (SocketAddr, tokio::sync::oneshot::Sender<()>) {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let (tx, rx) = tokio::sync::oneshot::channel::<()>();
        tokio::spawn(serve(
            listener,
            router,
            async {
                let _ = rx.await;
            },
            Duration::from_secs(1),
        ));
        (addr, tx)
    }

    #[tokio::test]
    async fn probe_succeeds_on_2xx() {
        let (addr, _stop) = spawn(app("test")).await;
        probe(addr, "/livez", Duration::from_secs(1))
            .await
            .expect("healthy");
    }

    #[tokio::test]
    async fn probe_fails_on_non_2xx() {
        let (addr, _stop) = spawn(app("test")).await;
        let err = probe(addr, "/missing", Duration::from_secs(1))
            .await
            .expect_err("404 is unhealthy");
        assert!(err.to_string().contains("HTTP 404"), "{err}");
    }

    #[tokio::test]
    async fn probe_fails_when_nothing_listens() {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        drop(listener);
        assert!(probe(addr, "/livez", Duration::from_secs(1)).await.is_err());
    }

    #[tokio::test]
    async fn probe_times_out_on_slow_endpoint() {
        let (addr, _stop) = spawn(slow_router(Duration::from_secs(5))).await;
        let err = probe(addr, "/slow", Duration::from_millis(50))
            .await
            .expect_err("must time out");
        assert_eq!(err.kind(), io::ErrorKind::TimedOut);
    }

    #[tokio::test]
    async fn probe_rejects_non_http_response() {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let peer = tokio::spawn(async move {
            let (mut sock, _) = listener.accept().await.expect("accept");
            sock.write_all(b"GARBAGE! 200\r\n").await.expect("write");
        });
        let err = probe(addr, "/livez", Duration::from_secs(1))
            .await
            .expect_err("must reject non-HTTP");
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        peer.await.expect("join");
    }

    #[test]
    fn healthcheck_addr_maps_wildcards_and_preserves_explicit_ips() {
        assert_eq!(
            healthcheck_addr("0.0.0.0:8081".parse().expect("addr")),
            "127.0.0.1:8081".parse().expect("addr")
        );
        assert_eq!(
            healthcheck_addr("[::]:8081".parse().expect("addr")),
            "[::1]:8081".parse().expect("addr")
        );
        assert_eq!(
            healthcheck_addr("127.0.0.2:9000".parse().expect("addr")),
            "127.0.0.2:9000".parse().expect("addr")
        );
    }

    #[tokio::test]
    async fn metrics_endpoint_and_traceparent_header_work_end_to_end() {
        let router = app_with_telemetry(
            "test",
            MatchingRules::embedded_default(),
            Arc::new(SimulatedDirectory::default()),
            CircuitBreakerConfig::default(),
            Some("http://127.0.0.1:1".into()),
        );
        let req = Request::builder()
            .method("POST")
            .uri("/v1/vop/verify")
            .header(header::CONTENT_TYPE, "application/json")
            .header(
                "traceparent",
                "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
            )
            .body(Body::from(
                r#"{"iban":"ES7921000813610123456789","party_name":"María García López"}"#,
            ))
            .expect("req");
        let resp = router.clone().oneshot(req).await.expect("resp");
        assert_eq!(resp.status(), StatusCode::OK);
        let tp = resp
            .headers()
            .get("traceparent")
            .and_then(|v| v.to_str().ok())
            .expect("traceparent response header");
        assert!(tp.starts_with("00-4bf92f3577b34da6a3ce929d0e0e4736-"));

        let m_req = Request::builder()
            .method("GET")
            .uri("/metrics")
            .body(Body::empty())
            .expect("metrics req");
        let m_resp = router.oneshot(m_req).await.expect("metrics resp");
        assert_eq!(m_resp.status(), StatusCode::OK);
        let m_bytes = m_resp.into_body().collect().await.expect("body").to_bytes();
        let m_text = String::from_utf8(m_bytes.to_vec()).expect("utf8");
        assert!(
            m_text.contains("euroclear_vop_outcomes_total{outcome=\"MTCH\",degraded=\"false\"} 1")
        );
    }
}
