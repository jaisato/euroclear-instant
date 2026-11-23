//! Runtime configuration loaded from environment variables.

use std::{net::SocketAddr, time::Duration};

/// Default listen address for the VoP service.
pub const DEFAULT_LISTEN_ADDR: &str = "0.0.0.0:8081";
/// Default deployment environment name.
pub const DEFAULT_ENVIRONMENT: &str = "local";
/// Default upper bound for draining in-flight requests on shutdown.
pub const DEFAULT_SHUTDOWN_TIMEOUT: Duration = Duration::from_secs(15);

/// Settings for the VoP service.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Config {
    /// Socket address the HTTP server binds to (`HTTP_ADDR`). Like the Go
    /// services, `:8081` means "all interfaces, port 8081".
    pub listen_addr: SocketAddr,
    /// Deployment environment (`APP_ENV`).
    pub environment: String,
    /// Graceful shutdown deadline (`SHUTDOWN_TIMEOUT`, e.g. `15s`, `500ms`).
    pub shutdown_timeout: Duration,
}

/// Configuration errors.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum ConfigError {
    /// `HTTP_ADDR` is not a valid `host:port` or `:port` socket address.
    #[error("invalid HTTP_ADDR {0:?}: expected ip:port or :port")]
    InvalidListenAddr(String),
    /// `SHUTDOWN_TIMEOUT` is not a positive duration such as `15s` or `500ms`.
    #[error("invalid SHUTDOWN_TIMEOUT {0:?}: expected a positive duration like 15s or 500ms")]
    InvalidShutdownTimeout(String),
}

impl Config {
    /// Builds the configuration using `get` to read variables, so tests do
    /// not depend on the process environment.
    pub fn from_env(get: impl Fn(&str) -> Option<String>) -> Result<Self, ConfigError> {
        let value = |key: &str| {
            get(key)
                .map(|v| v.trim().to_owned())
                .filter(|v| !v.is_empty())
        };

        let listen_addr = match value("HTTP_ADDR") {
            None => DEFAULT_LISTEN_ADDR.parse().expect("valid default address"),
            Some(raw) => parse_listen_addr(&raw)?,
        };
        let shutdown_timeout = match value("SHUTDOWN_TIMEOUT") {
            None => DEFAULT_SHUTDOWN_TIMEOUT,
            Some(raw) => parse_duration(&raw)?,
        };

        Ok(Self {
            listen_addr,
            environment: value("APP_ENV").unwrap_or_else(|| DEFAULT_ENVIRONMENT.to_owned()),
            shutdown_timeout,
        })
    }
}

fn parse_listen_addr(raw: &str) -> Result<SocketAddr, ConfigError> {
    let candidate = if raw.starts_with(':') {
        format!("0.0.0.0{raw}")
    } else {
        raw.to_owned()
    };
    candidate
        .parse()
        .map_err(|_| ConfigError::InvalidListenAddr(raw.to_owned()))
}

fn parse_duration(raw: &str) -> Result<Duration, ConfigError> {
    let invalid = || ConfigError::InvalidShutdownTimeout(raw.to_owned());
    let (number, to_duration): (&str, fn(u64) -> Duration) = if let Some(n) = raw.strip_suffix("ms")
    {
        (n, Duration::from_millis)
    } else if let Some(n) = raw.strip_suffix('s') {
        (n, Duration::from_secs)
    } else {
        return Err(invalid());
    };
    match number.parse::<u64>() {
        Ok(n) if n > 0 => Ok(to_duration(n)),
        _ => Err(invalid()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;

    fn source(pairs: &[(&str, &str)]) -> impl Fn(&str) -> Option<String> {
        let map: HashMap<String, String> = pairs
            .iter()
            .map(|(k, v)| ((*k).to_owned(), (*v).to_owned()))
            .collect();
        move |key| map.get(key).cloned()
    }

    #[test]
    fn defaults_apply_when_unset_or_blank() {
        let cfg = Config::from_env(source(&[("APP_ENV", "  ")])).expect("valid");
        assert_eq!(cfg.listen_addr, DEFAULT_LISTEN_ADDR.parse().expect("addr"));
        assert_eq!(cfg.environment, DEFAULT_ENVIRONMENT);
        assert_eq!(cfg.shutdown_timeout, DEFAULT_SHUTDOWN_TIMEOUT);
    }

    #[test]
    fn overrides_are_trimmed() {
        let cfg = Config::from_env(source(&[
            ("HTTP_ADDR", " 127.0.0.1:9090 "),
            ("APP_ENV", "prod"),
            ("SHUTDOWN_TIMEOUT", "3s"),
        ]))
        .expect("valid");
        assert_eq!(cfg.listen_addr.port(), 9090);
        assert_eq!(cfg.environment, "prod");
        assert_eq!(cfg.shutdown_timeout, Duration::from_secs(3));
    }

    #[test]
    fn go_style_port_only_address_binds_all_interfaces() {
        let cfg = Config::from_env(source(&[("HTTP_ADDR", ":8081")])).expect("valid");
        assert_eq!(cfg.listen_addr, "0.0.0.0:8081".parse().expect("addr"));
    }

    #[test]
    fn millisecond_durations_are_supported() {
        let cfg = Config::from_env(source(&[("SHUTDOWN_TIMEOUT", "250ms")])).expect("valid");
        assert_eq!(cfg.shutdown_timeout, Duration::from_millis(250));
    }

    #[test]
    fn invalid_address_is_reported() {
        let err = Config::from_env(source(&[("HTTP_ADDR", "nope")])).expect_err("invalid");
        assert_eq!(err, ConfigError::InvalidListenAddr("nope".into()));
        assert!(err.to_string().contains("ip:port"));
    }

    #[test]
    fn invalid_durations_are_reported() {
        for raw in ["soon", "0s", "-1s", "1.5s", "10m"] {
            let err = Config::from_env(source(&[("SHUTDOWN_TIMEOUT", raw)])).expect_err(raw);
            assert_eq!(
                err,
                ConfigError::InvalidShutdownTimeout(raw.into()),
                "{raw}"
            );
        }
    }
}
