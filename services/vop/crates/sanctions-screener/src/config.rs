//! Runtime configuration for the `sanctions-screener` batch job.

use std::{path::PathBuf, time::Duration};

/// Default TTL for Redis sanctions directory entries (48 hours, surviving one
/// missed daily run while intraday refreshes keep it current).
pub const DEFAULT_TTL_SECS: u64 = 172_800;
/// Default timeout for HTTP feed downloads and Redis operations.
pub const DEFAULT_IO_TIMEOUT: Duration = Duration::from_secs(15);

/// Configuration loaded from environment variables.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Config {
    /// Path or `http://` URL of the EU Consolidated Financial Sanctions XML feed
    /// (`SANCTIONS_FEED_URL`). When unset, uses the embedded sample fixture.
    pub feed_url: Option<String>,
    /// PostgreSQL connection string (`DATABASE_URL`).
    pub database_url: String,
    /// Redis connection string (`REDIS_URL`).
    pub redis_url: String,
    /// Redis TTL in seconds for `sanc:{iban_hash}` keys (`SANCTIONS_TTL_SECS`).
    pub ttl_secs: u64,
    /// Network/I/O timeout (`SANCTIONS_IO_TIMEOUT`, e.g. `15s`, `500ms`).
    pub io_timeout: Duration,
    /// When `true`, forces a full screening pass even if ETag/SHA-256 is unchanged
    /// (`SANCTIONS_FORCE_REFRESH`).
    pub force_refresh: bool,
    /// Optional custom `vop-rules.toml` path (`VOP_RULES_PATH`).
    pub rules_path: Option<PathBuf>,
}

/// Configuration validation errors.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum ConfigError {
    /// A required environment variable was unset or blank.
    #[error("missing required environment variable {0}")]
    MissingRequired(&'static str),
    /// `SANCTIONS_TTL_SECS` was not a positive integer.
    #[error("invalid SANCTIONS_TTL_SECS {0:?}: expected a positive integer")]
    InvalidTtl(String),
    /// `SANCTIONS_IO_TIMEOUT` was not a positive duration (`15s`, `500ms`).
    #[error("invalid SANCTIONS_IO_TIMEOUT {0:?}: expected a positive duration like 15s or 500ms")]
    InvalidTimeout(String),
    /// `SANCTIONS_FORCE_REFRESH` was not a boolean (`true`/`false`/`1`/`0`).
    #[error("invalid SANCTIONS_FORCE_REFRESH {0:?}: expected true or false")]
    InvalidBool(String),
}

impl Config {
    /// Builds configuration from `get` so tests do not mutate process env.
    pub fn from_env(get: impl Fn(&str) -> Option<String>) -> Result<Self, ConfigError> {
        let val = |k: &str| {
            get(k)
                .map(|v| v.trim().to_owned())
                .filter(|v| !v.is_empty())
        };

        let database_url =
            val("DATABASE_URL").ok_or(ConfigError::MissingRequired("DATABASE_URL"))?;
        let redis_url = val("REDIS_URL").ok_or(ConfigError::MissingRequired("REDIS_URL"))?;

        let ttl_secs = match val("SANCTIONS_TTL_SECS") {
            None => DEFAULT_TTL_SECS,
            Some(raw) => match raw.parse::<u64>() {
                Ok(n) if n > 0 => n,
                _ => return Err(ConfigError::InvalidTtl(raw)),
            },
        };
        let io_timeout = match val("SANCTIONS_IO_TIMEOUT") {
            None => DEFAULT_IO_TIMEOUT,
            Some(raw) => parse_duration(&raw)?,
        };
        let force_refresh = match val("SANCTIONS_FORCE_REFRESH") {
            None => false,
            Some(raw) => match raw.to_ascii_lowercase().as_str() {
                "true" | "1" | "yes" => true,
                "false" | "0" | "no" => false,
                _ => return Err(ConfigError::InvalidBool(raw)),
            },
        };

        Ok(Self {
            feed_url: val("SANCTIONS_FEED_URL"),
            database_url,
            redis_url,
            ttl_secs,
            io_timeout,
            force_refresh,
            rules_path: val("VOP_RULES_PATH").map(PathBuf::from),
        })
    }
}

fn parse_duration(raw: &str) -> Result<Duration, ConfigError> {
    let (num, ctor): (&str, fn(u64) -> Duration) = if let Some(n) = raw.strip_suffix("ms") {
        (n, Duration::from_millis)
    } else if let Some(n) = raw.strip_suffix('s') {
        (n, Duration::from_secs)
    } else {
        return Err(ConfigError::InvalidTimeout(raw.to_owned()));
    };
    match num.parse::<u64>() {
        Ok(n) if n > 0 => Ok(ctor(n)),
        _ => Err(ConfigError::InvalidTimeout(raw.to_owned())),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;

    fn env(pairs: &[(&str, &str)]) -> impl Fn(&str) -> Option<String> {
        let map: HashMap<String, String> = pairs
            .iter()
            .map(|(k, v)| ((*k).to_owned(), (*v).to_owned()))
            .collect();
        move |k| map.get(k).cloned()
    }

    #[test]
    fn loads_defaults_and_overrides() {
        let cfg = Config::from_env(env(&[
            ("DATABASE_URL", "postgres://ledger:pw@db:5432/ledger"),
            ("REDIS_URL", "redis://redis:6379/0"),
        ]))
        .expect("valid defaults");
        assert_eq!(cfg.ttl_secs, DEFAULT_TTL_SECS);
        assert_eq!(cfg.io_timeout, DEFAULT_IO_TIMEOUT);
        assert!(!cfg.force_refresh);
        assert_eq!(cfg.feed_url, None);

        let custom = Config::from_env(env(&[
            ("DATABASE_URL", "postgres://db"),
            ("REDIS_URL", "redis://r"),
            ("SANCTIONS_FEED_URL", "http://mirror/eu.xml"),
            ("SANCTIONS_TTL_SECS", "3600"),
            ("SANCTIONS_IO_TIMEOUT", "500ms"),
            ("SANCTIONS_FORCE_REFRESH", "true"),
            ("VOP_RULES_PATH", "/etc/vop/rules.toml"),
        ]))
        .expect("valid overrides");
        assert_eq!(custom.feed_url.as_deref(), Some("http://mirror/eu.xml"));
        assert_eq!(custom.ttl_secs, 3600);
        assert_eq!(custom.io_timeout, Duration::from_millis(500));
        assert!(custom.force_refresh);
        assert_eq!(
            custom.rules_path,
            Some(PathBuf::from("/etc/vop/rules.toml"))
        );

        let false_flag = Config::from_env(env(&[
            ("DATABASE_URL", "postgres://db"),
            ("REDIS_URL", "redis://r"),
            ("SANCTIONS_IO_TIMEOUT", "10s"),
            ("SANCTIONS_FORCE_REFRESH", "0"),
        ]))
        .expect("false flag");
        assert!(!false_flag.force_refresh);
    }

    #[test]
    fn rejects_missing_and_invalid_values() {
        assert_eq!(
            Config::from_env(env(&[("REDIS_URL", "redis://r")])).expect_err("db"),
            ConfigError::MissingRequired("DATABASE_URL")
        );
        assert_eq!(
            Config::from_env(env(&[("DATABASE_URL", "postgres://db")])).expect_err("redis"),
            ConfigError::MissingRequired("REDIS_URL")
        );
        assert!(
            Config::from_env(env(&[
                ("DATABASE_URL", "postgres://db"),
                ("REDIS_URL", "redis://r"),
                ("SANCTIONS_TTL_SECS", "0"),
            ]))
            .is_err()
        );
        assert!(
            Config::from_env(env(&[
                ("DATABASE_URL", "postgres://db"),
                ("REDIS_URL", "redis://r"),
                ("SANCTIONS_IO_TIMEOUT", "bad"),
            ]))
            .is_err()
        );
        assert!(
            Config::from_env(env(&[
                ("DATABASE_URL", "postgres://db"),
                ("REDIS_URL", "redis://r"),
                ("SANCTIONS_IO_TIMEOUT", "0s"),
            ]))
            .is_err()
        );
        assert!(
            Config::from_env(env(&[
                ("DATABASE_URL", "postgres://db"),
                ("REDIS_URL", "redis://r"),
                ("SANCTIONS_FORCE_REFRESH", "maybe"),
            ]))
            .is_err()
        );
    }
}
