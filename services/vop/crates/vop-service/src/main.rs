//! Process entrypoint: tracing, configuration and signal handling only.
//! All behaviour lives in the library crate and is unit-tested there.
//!
//! `vop-service healthcheck` probes the local `/livez` endpoint and exits
//! non-zero when unhealthy (Docker HEALTHCHECK in the distroless image).

use std::{process::ExitCode, sync::Arc, time::Duration};
use tokio::net::TcpListener;
use tracing_subscriber::EnvFilter;
use vop_service::{
    SERVICE_NAME, app_with_telemetry, config::Config, directory::SimulatedDirectory,
    healthcheck_addr, load_rules, probe, serve,
};

#[tokio::main]
async fn main() -> Result<ExitCode, Box<dyn std::error::Error>> {
    let cfg = Config::from_env(|key| std::env::var(key).ok())?;

    if std::env::args().nth(1).as_deref() == Some("healthcheck") {
        let target = healthcheck_addr(cfg.listen_addr);
        return Ok(
            match probe(target, "/livez", Duration::from_secs(3)).await {
                Ok(()) => ExitCode::SUCCESS,
                Err(err) => {
                    eprintln!("{err}");
                    ExitCode::FAILURE
                }
            },
        );
    }

    tracing_subscriber::fmt()
        .json()
        .with_env_filter(
            EnvFilter::try_from_default_env().unwrap_or_else(|_| EnvFilter::new("info")),
        )
        .init();

    let rules = load_rules(cfg.rules_path.as_deref())?;
    let listener = TcpListener::bind(cfg.listen_addr).await?;
    tracing::info!(
        service = SERVICE_NAME,
        addr = %cfg.listen_addr,
        env = %cfg.environment,
        rules_version = %rules.version,
        "http server listening"
    );

    serve(
        listener,
        app_with_telemetry(
            cfg.environment,
            rules,
            Arc::new(SimulatedDirectory::default()),
            cfg.circuit_breaker,
            cfg.otlp_endpoint,
        ),
        shutdown_signal(),
        cfg.shutdown_timeout,
    )
    .await?;
    tracing::info!(service = SERVICE_NAME, "http server stopped");
    Ok(ExitCode::SUCCESS)
}

/// Resolves on SIGINT or SIGTERM. If a handler cannot be installed, that
/// source is ignored (never resolves) instead of triggering an instant
/// shutdown right after startup.
async fn shutdown_signal() {
    let ctrl_c = async {
        if let Err(err) = tokio::signal::ctrl_c().await {
            tracing::error!(%err, "failed to install SIGINT handler");
            std::future::pending::<()>().await;
        }
    };
    #[cfg(unix)]
    let terminate = async {
        match tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate()) {
            Ok(mut sig) => {
                sig.recv().await;
            }
            Err(err) => {
                tracing::error!(%err, "failed to install SIGTERM handler");
                std::future::pending::<()>().await;
            }
        }
    };
    #[cfg(not(unix))]
    let terminate = std::future::pending::<()>();

    tokio::select! {
        () = ctrl_c => {},
        () = terminate => {},
    }
    tracing::info!(service = SERVICE_NAME, "shutdown signal received");
}
