//! Per-PSP async circuit breaker protecting VoP requests against slow or
//! failing responding Payment Service Providers (ADR-0004).
//!
//! States follow the classic closed -> open -> half-open -> closed lifecycle:
//! - **Closed**: calls pass through; consecutive transport/timeout failures
//!   reaching `failure_threshold` open the circuit.
//! - **Open**: calls short-circuit immediately with [`CircuitError::Open`] until
//!   `open_cooldown` elapses.
//! - **HalfOpen**: up to `half_open_max_probes` concurrent probes are admitted;
//!   a single success closes the circuit, while any failure re-opens it. A drop
//!   guard ensures cancelled probes never wedge the breaker in `HalfOpen`.

use serde::{Deserialize, Serialize};
use std::{
    collections::HashMap,
    future::Future,
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

/// Default consecutive failure count before opening the circuit.
pub const DEFAULT_FAILURE_THRESHOLD: u32 = 3;
/// Default cooldown before transitioning from `Open` to `HalfOpen`.
pub const DEFAULT_OPEN_COOLDOWN: Duration = Duration::from_secs(15);
/// Default maximum concurrent probe calls admitted in `HalfOpen`.
pub const DEFAULT_HALF_OPEN_MAX_PROBES: u32 = 1;
/// Default per-PSP lookup timeout (protects the 10 s SEPA Instant deadline).
pub const DEFAULT_CALL_TIMEOUT: Duration = Duration::from_millis(500);
/// Upper bound on distinct per-PSP circuits tracked in memory.
const MAX_TRACKED_PSPS: usize = 256;

/// Observable state of a circuit breaker.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CircuitState {
    /// Normal operation: traffic flows to the responding PSP.
    Closed,
    /// Short-circuiting: PSP is treated as unavailable until cooldown expires.
    Open,
    /// Recovery probing: limited traffic is allowed to test PSP health.
    HalfOpen,
}

/// Configuration for [`CircuitBreaker`] and [`PspCircuitRegistry`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CircuitBreakerConfig {
    /// Consecutive transport/timeout failures required to open the circuit.
    pub failure_threshold: u32,
    /// Duration the circuit stays open before admitting a half-open probe.
    pub open_cooldown: Duration,
    /// Maximum concurrent calls allowed while in `HalfOpen`.
    pub half_open_max_probes: u32,
    /// Upper bound for a single downstream call.
    pub call_timeout: Duration,
}

impl Default for CircuitBreakerConfig {
    fn default() -> Self {
        Self {
            failure_threshold: DEFAULT_FAILURE_THRESHOLD,
            open_cooldown: DEFAULT_OPEN_COOLDOWN,
            half_open_max_probes: DEFAULT_HALF_OPEN_MAX_PROBES,
            call_timeout: DEFAULT_CALL_TIMEOUT,
        }
    }
}

/// Failure modes returned by [`CircuitBreaker::call`].
#[derive(Debug, PartialEq, Eq)]
pub enum CircuitError<E> {
    /// The circuit was already open (or half-open probe capacity was full).
    Open,
    /// The downstream call exceeded `call_timeout`.
    Timeout,
    /// The downstream call returned an error `E`.
    Inner(E),
}

#[derive(Debug)]
struct Inner {
    state: CircuitState,
    consecutive_failures: u32,
    opened_at: Option<Instant>,
    half_open_in_flight: u32,
}

/// Thread-safe async circuit breaker for a single downstream PSP.
#[derive(Debug, Clone)]
pub struct CircuitBreaker {
    cfg: CircuitBreakerConfig,
    inner: Arc<Mutex<Inner>>,
}

impl CircuitBreaker {
    /// Creates a new closed circuit breaker with the supplied configuration.
    /// Zero values for `failure_threshold` or `half_open_max_probes` are
    /// clamped to `1` so the state machine always makes progress.
    #[must_use]
    pub fn new(mut cfg: CircuitBreakerConfig) -> Self {
        cfg.failure_threshold = cfg.failure_threshold.max(1);
        cfg.half_open_max_probes = cfg.half_open_max_probes.max(1);
        Self {
            cfg,
            inner: Arc::new(Mutex::new(Inner {
                state: CircuitState::Closed,
                consecutive_failures: 0,
                opened_at: None,
                half_open_in_flight: 0,
            })),
        }
    }

    /// Returns the effective current state (accounting for elapsed cooldown).
    #[must_use]
    pub fn state(&self) -> CircuitState {
        let guard = self.lock();
        effective_state(&guard, self.cfg.open_cooldown, Instant::now())
    }

    /// Executes `fut` under the circuit breaker and `call_timeout`.
    ///
    /// Only errors for which `is_trip_failure(&err)` returns `true` (and
    /// timeouts) count as availability failures that can open the circuit.
    /// Clean domain rejections (e.g. account not found) reset the failure
    /// streak because the responding PSP answered normally.
    pub async fn call<F, T, E>(
        &self,
        fut: F,
        is_trip_failure: impl Fn(&E) -> bool,
    ) -> Result<T, CircuitError<E>>
    where
        F: Future<Output = Result<T, E>>,
    {
        let is_probe = self.try_acquire().ok_or(CircuitError::Open)?;
        let mut probe_guard = ProbeGuard::new(self, is_probe);

        let result = tokio::time::timeout(self.cfg.call_timeout, fut).await;
        match result {
            Ok(Ok(value)) => {
                probe_guard.complete_success();
                Ok(value)
            }
            Ok(Err(err)) => {
                if is_trip_failure(&err) {
                    probe_guard.complete_failure();
                } else {
                    probe_guard.complete_success();
                }
                Err(CircuitError::Inner(err))
            }
            Err(_) => {
                probe_guard.complete_failure();
                Err(CircuitError::Timeout)
            }
        }
    }

    fn try_acquire(&self) -> Option<bool> {
        let mut guard = self.lock();
        let now = Instant::now();
        match effective_state(&guard, self.cfg.open_cooldown, now) {
            CircuitState::Closed => Some(false),
            CircuitState::Open => None,
            CircuitState::HalfOpen => {
                if guard.state == CircuitState::Open {
                    guard.state = CircuitState::HalfOpen;
                    guard.half_open_in_flight = 0;
                }
                if guard.half_open_in_flight >= self.cfg.half_open_max_probes {
                    return None;
                }
                guard.half_open_in_flight += 1;
                Some(true)
            }
        }
    }

    fn record_success(&self, is_probe: bool) {
        let mut guard = self.lock();
        if is_probe {
            guard.half_open_in_flight = guard.half_open_in_flight.saturating_sub(1);
        }
        guard.state = CircuitState::Closed;
        guard.consecutive_failures = 0;
        guard.opened_at = None;
    }

    fn record_failure(&self, is_probe: bool) {
        let mut guard = self.lock();
        if is_probe {
            guard.half_open_in_flight = guard.half_open_in_flight.saturating_sub(1);
            guard.state = CircuitState::Open;
            guard.opened_at = Some(Instant::now());
            guard.consecutive_failures = self.cfg.failure_threshold;
            return;
        }
        guard.consecutive_failures = guard.consecutive_failures.saturating_add(1);
        if guard.consecutive_failures >= self.cfg.failure_threshold {
            guard.state = CircuitState::Open;
            guard.opened_at = Some(Instant::now());
        }
    }

    fn release_cancelled_probe(&self) {
        let mut guard = self.lock();
        guard.half_open_in_flight = guard.half_open_in_flight.saturating_sub(1);
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, Inner> {
        self.inner
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
    }
}

fn effective_state(inner: &Inner, cooldown: Duration, now: Instant) -> CircuitState {
    match inner.state {
        CircuitState::Open => match inner.opened_at {
            Some(opened) if now.saturating_duration_since(opened) >= cooldown => {
                CircuitState::HalfOpen
            }
            _ => CircuitState::Open,
        },
        other => other,
    }
}

/// Ensures that a `HalfOpen` probe cancelled mid-flight (dropped future) does
/// not permanently exhaust `half_open_max_probes`.
struct ProbeGuard<'a> {
    breaker: &'a CircuitBreaker,
    is_probe: bool,
    settled: bool,
}

impl<'a> ProbeGuard<'a> {
    fn new(breaker: &'a CircuitBreaker, is_probe: bool) -> Self {
        Self {
            breaker,
            is_probe,
            settled: false,
        }
    }

    fn complete_success(&mut self) {
        self.settled = true;
        self.breaker.record_success(self.is_probe);
    }

    fn complete_failure(&mut self) {
        self.settled = true;
        self.breaker.record_failure(self.is_probe);
    }
}

impl Drop for ProbeGuard<'_> {
    fn drop(&mut self) {
        if self.is_probe && !self.settled {
            self.breaker.release_cancelled_probe();
        }
    }
}

/// Bounded map of per-PSP [`CircuitBreaker`] instances keyed by PSP routing key
/// (BIC or IBAN bank prefix), isolating outages of one bank from healthy banks.
#[derive(Debug, Clone)]
pub struct PspCircuitRegistry {
    cfg: CircuitBreakerConfig,
    breakers: Arc<Mutex<HashMap<String, CircuitBreaker>>>,
}

impl PspCircuitRegistry {
    /// Creates an empty registry using `cfg` for newly created PSP breakers.
    #[must_use]
    pub fn new(cfg: CircuitBreakerConfig) -> Self {
        Self {
            cfg,
            breakers: Arc::new(Mutex::new(HashMap::new())),
        }
    }

    /// Returns the breaker for `psp_key`, creating one if absent.
    /// When the registry reaches capacity, closed idle breakers are pruned
    /// before inserting so memory remains bounded.
    #[must_use]
    pub fn for_psp(&self, psp_key: &str) -> CircuitBreaker {
        let mut map = self
            .breakers
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if let Some(existing) = map.get(psp_key) {
            return existing.clone();
        }
        if map.len() >= MAX_TRACKED_PSPS {
            map.retain(|_, cb| cb.state() != CircuitState::Closed);
            if map.len() >= MAX_TRACKED_PSPS {
                // Worst-case fallback: do not grow unbounded; return an ephemeral breaker.
                return CircuitBreaker::new(self.cfg);
            }
        }
        let cb = CircuitBreaker::new(self.cfg);
        map.insert(psp_key.to_owned(), cb.clone());
        cb
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn fast_cfg() -> CircuitBreakerConfig {
        CircuitBreakerConfig {
            failure_threshold: 2,
            open_cooldown: Duration::from_millis(30),
            half_open_max_probes: 1,
            call_timeout: Duration::from_millis(40),
        }
    }

    #[tokio::test]
    async fn closed_to_open_to_half_open_to_closed_lifecycle() {
        let cb = CircuitBreaker::new(fast_cfg());
        assert_eq!(cb.state(), CircuitState::Closed);

        // Non-tripping domain error keeps breaker closed and resets streak.
        let r: Result<(), CircuitError<&str>> =
            cb.call(async { Err("not_found") }, |_| false).await;
        assert_eq!(r, Err(CircuitError::Inner("not_found")));
        assert_eq!(cb.state(), CircuitState::Closed);

        // Two consecutive transport failures open the circuit.
        for _ in 0..2 {
            let r: Result<(), CircuitError<&str>> = cb.call(async { Err("down") }, |_| true).await;
            assert_eq!(r, Err(CircuitError::Inner("down")));
        }
        assert_eq!(cb.state(), CircuitState::Open);

        // While open, calls short-circuit immediately without running future.
        let r: Result<(), CircuitError<&str>> = cb.call(async { Ok(()) }, |_| true).await;
        assert_eq!(r, Err(CircuitError::Open));

        // After cooldown, state transitions to HalfOpen and a healthy probe closes it.
        tokio::time::sleep(Duration::from_millis(40)).await;
        assert_eq!(cb.state(), CircuitState::HalfOpen);

        let r: Result<&str, CircuitError<&str>> = cb.call(async { Ok("ok") }, |_| true).await;
        assert_eq!(r, Ok("ok"));
        assert_eq!(cb.state(), CircuitState::Closed);
    }

    #[tokio::test]
    async fn failed_half_open_probe_reopens_circuit() {
        let cb = CircuitBreaker::new(fast_cfg());
        for _ in 0..2 {
            let _: Result<(), _> = cb.call(async { Err("down") }, |_| true).await;
        }
        tokio::time::sleep(Duration::from_millis(40)).await;
        assert_eq!(cb.state(), CircuitState::HalfOpen);

        let r: Result<(), CircuitError<&str>> =
            cb.call(async { Err("still_down") }, |_| true).await;
        assert_eq!(r, Err(CircuitError::Inner("still_down")));
        assert_eq!(cb.state(), CircuitState::Open);
    }

    #[tokio::test]
    async fn timeout_trips_circuit_and_half_open_limits_concurrent_probes() {
        let cb = CircuitBreaker::new(CircuitBreakerConfig {
            failure_threshold: 1,
            open_cooldown: Duration::from_millis(25),
            half_open_max_probes: 1,
            call_timeout: Duration::from_millis(30),
        });

        let r: Result<(), CircuitError<&str>> = cb
            .call(
                async {
                    tokio::time::sleep(Duration::from_millis(120)).await;
                    Ok(())
                },
                |_| true,
            )
            .await;
        assert_eq!(r, Err(CircuitError::Timeout));
        assert_eq!(cb.state(), CircuitState::Open);

        tokio::time::sleep(Duration::from_millis(35)).await;

        // First probe acquires the single half-open slot; second is rejected immediately.
        let cb1 = cb.clone();
        let probe = tokio::spawn(async move {
            cb1.call(
                async {
                    tokio::time::sleep(Duration::from_millis(15)).await;
                    Ok::<_, &str>("recovered")
                },
                |_| true,
            )
            .await
        });
        tokio::time::sleep(Duration::from_millis(5)).await;
        let concurrent: Result<(), CircuitError<&str>> = cb.call(async { Ok(()) }, |_| true).await;
        assert_eq!(concurrent, Err(CircuitError::Open));

        assert_eq!(probe.await.expect("join"), Ok("recovered"));
        assert_eq!(cb.state(), CircuitState::Closed);
    }

    #[tokio::test]
    async fn cancelled_half_open_probe_releases_slot() {
        let cb = CircuitBreaker::new(CircuitBreakerConfig {
            failure_threshold: 1,
            open_cooldown: Duration::from_millis(20),
            half_open_max_probes: 1,
            call_timeout: Duration::from_secs(1),
        });
        let _: Result<(), _> = cb.call(async { Err("boom") }, |_| true).await;
        tokio::time::sleep(Duration::from_millis(30)).await;

        let cb_clone = cb.clone();
        let handle = tokio::spawn(async move {
            let _: Result<(), CircuitError<&str>> = cb_clone
                .call(std::future::pending::<Result<(), &str>>(), |_| true)
                .await;
        });
        tokio::time::sleep(Duration::from_millis(5)).await;
        handle.abort();
        let _ = handle.await;

        // Probe slot was released on drop, so a subsequent probe succeeds and closes the circuit.
        let r: Result<&str, CircuitError<&str>> = cb.call(async { Ok("ok") }, |_| true).await;
        assert_eq!(r, Ok("ok"));
        assert_eq!(cb.state(), CircuitState::Closed);
    }

    #[tokio::test]
    async fn registry_isolates_psps_and_enforces_capacity_bound() {
        let reg = PspCircuitRegistry::new(CircuitBreakerConfig {
            failure_threshold: 1,
            open_cooldown: Duration::from_secs(60),
            half_open_max_probes: 1,
            call_timeout: Duration::from_millis(50),
        });

        let bad = reg.for_psp("FAILDEFFXXX");
        let _: Result<(), _> = bad.call(async { Err("down") }, |_| true).await;
        assert_eq!(reg.for_psp("FAILDEFFXXX").state(), CircuitState::Open);
        assert_eq!(reg.for_psp("CAIXESBBXXX").state(), CircuitState::Closed);

        // Fill beyond MAX_TRACKED_PSPS to exercise closed-entry pruning.
        for i in 0..=MAX_TRACKED_PSPS {
            let _ = reg.for_psp(&format!("BANK{i:04}XXX"));
        }
        // Open PSP must have been retained across pruning.
        assert_eq!(reg.for_psp("FAILDEFFXXX").state(), CircuitState::Open);

        // Also exercise the all-open fallback cap.
        for i in 0..MAX_TRACKED_PSPS {
            let cb = reg.for_psp(&format!("OPEN{i:04}XXX"));
            let _: Result<(), _> = cb.call(async { Err("down") }, |_| true).await;
        }
        let overflow = reg.for_psp("OVERFLOWXXX");
        assert_eq!(overflow.state(), CircuitState::Closed);
    }
}
