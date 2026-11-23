//! HTTP service exposing EPC Verification of Payee (VoP) checks.
//!
//! The router is built by [`app`] and served by [`serve`]; `main.rs` only
//! wires process concerns (tracing, signals) so this crate is fully testable.

pub mod config;

use axum::{Json, Router, extract::State, http::StatusCode, routing::get};
use serde::{Deserialize, Serialize};
use std::{future::Future, io, time::Duration};
use tokio::net::TcpListener;
use tower_http::timeout::TimeoutLayer;

/// Name reported in logs, traces and `/v1/info`.
pub const SERVICE_NAME: &str = "vop-service";
/// Upper bound for any single request (VoP checks target < 5 ms p99).
pub const REQUEST_TIMEOUT: Duration = Duration::from_secs(10);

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
    /// VoP outcome codes supported by this engine.
    pub outcomes: Vec<String>,
}

#[derive(Clone)]
struct AppState {
    environment: String,
}

/// Builds the HTTP router with a per-request timeout.
pub fn app(environment: impl Into<String>) -> Router {
    with_timeout(
        Router::new()
            .route("/livez", get(health))
            .route("/readyz", get(health))
            .route("/v1/info", get(info))
            .with_state(AppState {
                environment: environment.into(),
            }),
        REQUEST_TIMEOUT,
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
        outcomes: vop_core::MatchOutcome::ALL
            .iter()
            .map(ToString::to_string)
            .collect(),
    })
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

#[cfg(test)]
mod tests {
    use super::*;
    use axum::{body::Body, http::Request};
    use http_body_util::BodyExt;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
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
        assert_eq!(body.outcomes, vec!["MTCH", "CMTC", "NMTC", "NOAP"]);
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
}
