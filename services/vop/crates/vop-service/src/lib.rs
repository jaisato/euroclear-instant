//! HTTP service exposing EPC Verification of Payee (VoP) checks.
//!
//! The router is built by [`app`] and served by [`serve`]; `main.rs` only
//! wires process concerns (tracing, signals) so this crate is fully testable.

pub mod config;

use axum::{Json, Router, extract::State, routing::get};
use serde::{Deserialize, Serialize};
use std::{future::Future, io};
use tokio::net::TcpListener;

/// Name reported in logs, traces and `/v1/info`.
pub const SERVICE_NAME: &str = "vop-service";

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

/// Builds the HTTP router.
pub fn app(environment: impl Into<String>) -> Router {
    Router::new()
        .route("/livez", get(health))
        .route("/readyz", get(health))
        .route("/v1/info", get(info))
        .with_state(AppState {
            environment: environment.into(),
        })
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
/// in-flight requests gracefully.
pub async fn serve(
    listener: TcpListener,
    router: Router,
    shutdown: impl Future<Output = ()> + Send + 'static,
) -> io::Result<()> {
    axum::serve(listener, router)
        .with_graceful_shutdown(shutdown)
        .await
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::{body::Body, http::Request, http::StatusCode};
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
    async fn serve_handles_requests_and_shuts_down_gracefully() {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let (tx, rx) = tokio::sync::oneshot::channel::<()>();
        let server = tokio::spawn(serve(listener, app("test"), async {
            let _ = rx.await;
        }));

        let mut stream = tokio::net::TcpStream::connect(addr).await.expect("connect");
        stream
            .write_all(b"GET /livez HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
            .await
            .expect("write");
        let mut response = String::new();
        stream.read_to_string(&mut response).await.expect("read");
        assert!(response.starts_with("HTTP/1.1 200 OK"), "{response}");
        assert!(response.ends_with("{\"status\":\"ok\"}"), "{response}");

        tx.send(()).expect("signal shutdown");
        server.await.expect("join").expect("serve result");
    }
}
