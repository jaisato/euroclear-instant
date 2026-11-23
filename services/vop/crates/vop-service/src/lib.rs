//! HTTP service exposing EPC Verification of Payee (VoP) checks.
//!
//! The router is built by [`app`] and served by [`serve`]; `main.rs` only
//! wires process concerns (tracing, signals) so this crate is fully testable.

pub mod config;

use axum::{Json, Router, extract::State, http::StatusCode, routing::get};
use serde::{Deserialize, Serialize};
use std::{
    future::Future,
    io,
    net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr},
    time::Duration,
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::{TcpListener, TcpStream},
};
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
}
