//! Runtime configuration loaded from environment variables.

use crate::circuit_breaker::{
    CircuitBreakerConfig, DEFAULT_CALL_TIMEOUT, DEFAULT_FAILURE_THRESHOLD,
    DEFAULT_HALF_OPEN_MAX_PROBES, DEFAULT_OPEN_COOLDOWN,
};
use std::{net::SocketAddr, path::PathBuf, time::Duration};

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
    /// Optional path to a custom `vop-rules.toml` (`VOP_RULES_PATH`).
    /// Falls back to the embedded rule table when unset.
    pub rules_path: Option<PathBuf>,
    /// Optional OTLP/HTTP trace endpoint (`OTEL_EXPORTER_OTLP_ENDPOINT`).
    pub otlp_endpoint: Option<String>,
    /// Per-PSP circuit breaker and downstream lookup timeout settings.
    pub circuit_breaker: CircuitBreakerConfig,
}

/// Configuration errors.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum ConfigError {
    /// `HTTP_ADDR` is not a valid `host:port` or `:port` socket address.
    #[error("invalid HTTP_ADDR {0:?}: expected ip:port or :port")]
    InvalidListenAddr(String),
    /// A duration env var is not a positive duration such as `15s` or `500ms`.
    #[error("invalid {var} {value:?}: expected a positive duration like 15s or 500ms")]
    InvalidDuration {
        /// Environment variable name.
        var: &'static str,
        /// Rejected raw value.
        value: String,
    },
    /// `VOP_CB_FAILURE_THRESHOLD` is not a positive integer.
    #[error("invalid VOP_CB_FAILURE_THRESHOLD {0:?}: expected a positive integer")]
    InvalidFailureThreshold(String),
    /// `VOP_CALL_TIMEOUT` must be strictly shorter than the outer HTTP request timeout.
    #[error("invalid VOP_CALL_TIMEOUT {0:?}: must be less than REQUEST_TIMEOUT ({1:?})")]
    CallTimeoutTooLong(Duration, Duration),
    /// `OTEL_EXPORTER_OTLP_ENDPOINT` is not a valid plain `http://host[:port][/path]` URI.
    #[error("invalid OTEL_EXPORTER_OTLP_ENDPOINT {0:?}: expected http://host[:port][/path]")]
    InvalidOtlpEndpoint(String),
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
            Some(raw) => parse_duration("SHUTDOWN_TIMEOUT", &raw)?,
        };
        let call_timeout = match value("VOP_CALL_TIMEOUT") {
            None => DEFAULT_CALL_TIMEOUT,
            Some(raw) => parse_duration("VOP_CALL_TIMEOUT", &raw)?,
        };
        if call_timeout >= crate::REQUEST_TIMEOUT {
            return Err(ConfigError::CallTimeoutTooLong(
                call_timeout,
                crate::REQUEST_TIMEOUT,
            ));
        }
        let open_cooldown = match value("VOP_CB_OPEN_COOLDOWN") {
            None => DEFAULT_OPEN_COOLDOWN,
            Some(raw) => parse_duration("VOP_CB_OPEN_COOLDOWN", &raw)?,
        };
        let failure_threshold = match value("VOP_CB_FAILURE_THRESHOLD") {
            None => DEFAULT_FAILURE_THRESHOLD,
            Some(raw) => match raw.parse::<u32>() {
                Ok(n) if n > 0 => n,
                _ => return Err(ConfigError::InvalidFailureThreshold(raw)),
            },
        };

        let otlp_endpoint = match value("OTEL_EXPORTER_OTLP_ENDPOINT") {
            None => None,
            Some(raw) => {
                crate::telemetry::validate_otlp_endpoint(&raw)
                    .map_err(|_| ConfigError::InvalidOtlpEndpoint(raw.clone()))?;
                Some(raw)
            }
        };

        Ok(Self {
            listen_addr,
            environment: value("APP_ENV").unwrap_or_else(|| DEFAULT_ENVIRONMENT.to_owned()),
            shutdown_timeout,
            rules_path: value("VOP_RULES_PATH").map(PathBuf::from),
            otlp_endpoint,
            circuit_breaker: CircuitBreakerConfig {
                failure_threshold,
                open_cooldown,
                half_open_max_probes: DEFAULT_HALF_OPEN_MAX_PROBES,
                call_timeout,
            },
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

fn parse_duration(var: &'static str, raw: &str) -> Result<Duration, ConfigError> {
    let invalid = || ConfigError::InvalidDuration {
        var,
        value: raw.to_owned(),
    };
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
        assert_eq!(cfg.rules_path, None);
        assert_eq!(cfg.circuit_breaker, CircuitBreakerConfig::default());
    }

    #[test]
    fn overrides_are_trimmed() {
        let cfg = Config::from_env(source(&[
            ("HTTP_ADDR", " 127.0.0.1:9090 "),
            ("APP_ENV", "prod"),
            ("SHUTDOWN_TIMEOUT", "3s"),
            ("VOP_RULES_PATH", " /etc/vop/rules.toml "),
            ("OTEL_EXPORTER_OTLP_ENDPOINT", " http://otel-lgtm:4318 "),
            ("VOP_CALL_TIMEOUT", "250ms"),
            ("VOP_CB_FAILURE_THRESHOLD", "5"),
            ("VOP_CB_OPEN_COOLDOWN", "30s"),
        ]))
        .expect("valid");
        assert_eq!(cfg.listen_addr.port(), 9090);
        assert_eq!(cfg.environment, "prod");
        assert_eq!(cfg.shutdown_timeout, Duration::from_secs(3));
        assert_eq!(cfg.rules_path, Some(PathBuf::from("/etc/vop/rules.toml")));
        assert_eq!(cfg.otlp_endpoint.as_deref(), Some("http://otel-lgtm:4318"));
        assert_eq!(cfg.circuit_breaker.call_timeout, Duration::from_millis(250));
        assert_eq!(cfg.circuit_breaker.failure_threshold, 5);
        assert_eq!(cfg.circuit_breaker.open_cooldown, Duration::from_secs(30));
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
    fn invalid_durations_and_threshold_are_reported() {
        for raw in ["soon", "0s", "-1s", "1.5s", "10m"] {
            let err = Config::from_env(source(&[("SHUTDOWN_TIMEOUT", raw)])).expect_err(raw);
            assert_eq!(
                err,
                ConfigError::InvalidDuration {
                    var: "SHUTDOWN_TIMEOUT",
                    value: raw.into(),
                },
                "{raw}"
            );
        }
        assert!(
            Config::from_env(source(&[("VOP_CALL_TIMEOUT", "0ms")])).is_err(),
            "zero call timeout must fail"
        );
        assert_eq!(
            Config::from_env(source(&[("VOP_CALL_TIMEOUT", "10s")])).expect_err("too long"),
            ConfigError::CallTimeoutTooLong(Duration::from_secs(10), crate::REQUEST_TIMEOUT)
        );
        assert!(
            Config::from_env(source(&[("VOP_CB_OPEN_COOLDOWN", "bad")])).is_err(),
            "invalid cooldown must fail"
        );
        for bad in ["0", "-2", "abc"] {
            let err =
                Config::from_env(source(&[("VOP_CB_FAILURE_THRESHOLD", bad)])).expect_err(bad);
            assert_eq!(err, ConfigError::InvalidFailureThreshold(bad.into()));
        }
        for bad in [
            "https://otel-lgtm:4318",
            "http://user:pass@otel-lgtm:4318",
            "http://otel-lgtm:4318?foo=bar",
            "http://otel-lgtm:4318#frag",
            "not-a-uri",
        ] {
            let err =
                Config::from_env(source(&[("OTEL_EXPORTER_OTLP_ENDPOINT", bad)])).expect_err(bad);
            assert_eq!(err, ConfigError::InvalidOtlpEndpoint(bad.into()));
        }
    }
}
