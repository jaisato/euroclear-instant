//! Process entrypoint: tracing, configuration and signal handling only.
//! All behaviour lives in the library crate and is unit-tested there.

use tokio::net::TcpListener;
use tracing_subscriber::EnvFilter;
use vop_service::{SERVICE_NAME, app, config::Config, serve};

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    tracing_subscriber::fmt()
        .json()
        .with_env_filter(
            EnvFilter::try_from_default_env().unwrap_or_else(|_| EnvFilter::new("info")),
        )
        .init();

    let cfg = Config::from_env(|key| std::env::var(key).ok())?;
    let listener = TcpListener::bind(cfg.listen_addr).await?;
    tracing::info!(service = SERVICE_NAME, addr = %cfg.listen_addr, env = %cfg.environment, "http server listening");

    serve(listener, app(cfg.environment), shutdown_signal()).await?;
    tracing::info!(service = SERVICE_NAME, "http server stopped");
    Ok(())
}

async fn shutdown_signal() {
    let ctrl_c = async {
        let _ = tokio::signal::ctrl_c().await;
    };
    #[cfg(unix)]
    let terminate = async {
        if let Ok(mut sig) =
            tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())
        {
            sig.recv().await;
        }
    };
    #[cfg(not(unix))]
    let terminate = std::future::pending::<()>();

    tokio::select! {
        () = ctrl_c => {},
        () = terminate => {},
    }
}
