//! Runtime configuration loaded from environment variables.

use std::net::SocketAddr;

/// Default listen address for the VoP service.
pub const DEFAULT_LISTEN_ADDR: &str = "0.0.0.0:8081";
/// Default deployment environment name.
pub const DEFAULT_ENVIRONMENT: &str = "local";

/// Settings for the VoP service.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Config {
    /// Socket address the HTTP server binds to (`HTTP_ADDR`).
    pub listen_addr: SocketAddr,
    /// Deployment environment (`APP_ENV`).
    pub environment: String,
}

/// Configuration errors.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum ConfigError {
    /// `HTTP_ADDR` is not a valid `host:port` socket address.
    #[error("invalid HTTP_ADDR {0:?}: expected host:port")]
    InvalidListenAddr(String),
}

impl Config {
    /// Builds the configuration using `get` to read variables, so tests do
    /// not depend on the process environment.
    pub fn from_env(get: impl Fn(&str) -> Option<String>) -> Result<Self, ConfigError> {
        let value = |key: &str, default: &str| {
            get(key)
                .map(|v| v.trim().to_owned())
                .filter(|v| !v.is_empty())
                .unwrap_or_else(|| default.to_owned())
        };

        let raw_addr = value("HTTP_ADDR", DEFAULT_LISTEN_ADDR);
        let listen_addr = raw_addr
            .parse()
            .map_err(|_| ConfigError::InvalidListenAddr(raw_addr.clone()))?;

        Ok(Self {
            listen_addr,
            environment: value("APP_ENV", DEFAULT_ENVIRONMENT),
        })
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
    }

    #[test]
    fn overrides_are_trimmed() {
        let cfg = Config::from_env(source(&[
            ("HTTP_ADDR", " 127.0.0.1:9090 "),
            ("APP_ENV", "prod"),
        ]))
        .expect("valid");
        assert_eq!(cfg.listen_addr.port(), 9090);
        assert_eq!(cfg.environment, "prod");
    }

    #[test]
    fn invalid_address_is_reported() {
        let err = Config::from_env(source(&[("HTTP_ADDR", "nope")])).expect_err("invalid");
        assert_eq!(err, ConfigError::InvalidListenAddr("nope".into()));
        assert!(err.to_string().contains("host:port"));
    }
}
