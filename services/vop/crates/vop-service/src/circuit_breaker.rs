//! Per-PSP async circuit breaker protecting VoP requests against slow or
//! failing responding Payment Service Providers (ADR-0004).
//!
//! States follow the classic closed -> open -> half-open -> closed lifecycle
//! guarded by a monotonic transition generation counter so stale in-flight
//! calls from a previous generation can never corrupt a newer state:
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
    generation: u64,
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
                generation: 0,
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

    /// Returns `true` when the breaker is `Closed` with zero accumulated
    /// failures, meaning it is safe to evict when pruning idle PSP entries.
    #[must_use]
    pub fn is_clean_closed(&self) -> bool {
        let guard = self.lock();
        guard.state == CircuitState::Closed && guard.consecutive_failures == 0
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
        let (generation, is_probe) = self.try_acquire().ok_or(CircuitError::Open)?;
        let mut probe_guard = ProbeGuard::new(self, generation, is_probe);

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

    fn try_acquire(&self) -> Option<(u64, bool)> {
        let mut guard = self.lock();
        let now = Instant::now();
        match effective_state(&guard, self.cfg.open_cooldown, now) {
            CircuitState::Closed => Some((guard.generation, false)),
            CircuitState::Open => None,
            CircuitState::HalfOpen => {
                if guard.state == CircuitState::Open {
                    guard.state = CircuitState::HalfOpen;
                    guard.generation = guard.generation.wrapping_add(1);
                    guard.half_open_in_flight = 0;
                }
                if guard.half_open_in_flight >= self.cfg.half_open_max_probes {
                    return None;
                }
                guard.half_open_in_flight += 1;
                Some((guard.generation, true))
            }
        }
    }

    fn record_success(&self, generation: u64, is_probe: bool) {
        let mut guard = self.lock();
        if guard.generation != generation {
            // Outcome belongs to a superseded state generation; ignore it so
            // stale Closed/HalfOpen completions cannot corrupt newer state.
            return;
        }
        if is_probe {
            guard.half_open_in_flight = guard.half_open_in_flight.saturating_sub(1);
            guard.state = CircuitState::Closed;
            guard.generation = guard.generation.wrapping_add(1);
            guard.half_open_in_flight = 0;
        }
        guard.consecutive_failures = 0;
        guard.opened_at = None;
    }

    fn record_failure(&self, generation: u64, is_probe: bool) {
        let mut guard = self.lock();
        if guard.generation != generation {
            return;
        }
        if is_probe {
            guard.half_open_in_flight = 0;
            guard.state = CircuitState::Open;
            guard.generation = guard.generation.wrapping_add(1);
            guard.opened_at = Some(Instant::now());
            guard.consecutive_failures = self.cfg.failure_threshold;
            return;
        }
        guard.consecutive_failures = guard.consecutive_failures.saturating_add(1);
        if guard.consecutive_failures >= self.cfg.failure_threshold {
            guard.state = CircuitState::Open;
            guard.generation = guard.generation.wrapping_add(1);
            guard.opened_at = Some(Instant::now());
        }
    }

    fn release_cancelled_probe(&self, generation: u64) {
        let mut guard = self.lock();
        if guard.generation == generation && guard.state == CircuitState::HalfOpen {
            guard.half_open_in_flight = guard.half_open_in_flight.saturating_sub(1);
        }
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
    generation: u64,
    is_probe: bool,
    settled: bool,
}

impl<'a> ProbeGuard<'a> {
    fn new(breaker: &'a CircuitBreaker, generation: u64, is_probe: bool) -> Self {
        Self {
            breaker,
            generation,
            is_probe,
            settled: false,
        }
    }

    fn complete_success(&mut self) {
        self.settled = true;
        self.breaker.record_success(self.generation, self.is_probe);
    }

    fn complete_failure(&mut self) {
        self.settled = true;
        self.breaker.record_failure(self.generation, self.is_probe);
    }
}

impl Drop for ProbeGuard<'_> {
    fn drop(&mut self) {
        if self.is_probe && !self.settled {
            self.breaker.release_cancelled_probe(self.generation);
        }
    }
}

/// Bounded map of per-PSP [`CircuitBreaker`] instances keyed by PSP routing key
/// (canonical BIC or IBAN country+bank code), isolating outages of one bank
/// from healthy banks.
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
    /// When the registry reaches capacity, only clean idle (`Closed` with zero
    /// consecutive failures) breakers are pruned so partial failure streaks
    /// and open circuits are preserved.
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
            map.retain(|_, cb| !cb.is_clean_closed());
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
    use tokio::sync::{Notify, oneshot};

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
    async fn stale_closed_completion_cannot_corrupt_open_or_half_open_state() {
        let cb = CircuitBreaker::new(CircuitBreakerConfig {
            failure_threshold: 2,
            open_cooldown: Duration::from_secs(30),
            half_open_max_probes: 1,
            call_timeout: Duration::from_secs(2),
        });

        let started = Arc::new(Notify::new());
        let (release_tx, release_rx) = oneshot::channel::<()>();
        let cb_stale = cb.clone();
        let started_clone = Arc::clone(&started);
        let stale_ok = tokio::spawn(async move {
            cb_stale
                .call(
                    async move {
                        started_clone.notify_one();
                        let _ = release_rx.await;
                        Ok::<_, &str>("stale-ok")
                    },
                    |_| true,
                )
                .await
        });

        // Wait until stale_ok has acquired in generation 0 (Closed).
        started.notified().await;

        // Trip the circuit to Open (generation 1) while stale_ok is in flight.
        for _ in 0..2 {
            let _: Result<(), _> = cb.call(async { Err("down") }, |_| true).await;
        }
        assert_eq!(cb.state(), CircuitState::Open);

        // Complete stale_ok: must NOT prematurely re-close the Open circuit!
        release_tx.send(()).expect("release");
        assert_eq!(stale_ok.await.expect("join"), Ok("stale-ok"));
        assert_eq!(cb.state(), CircuitState::Open);
    }

    #[tokio::test]
    async fn half_open_multi_probe_race_respects_generation() {
        let cb = CircuitBreaker::new(CircuitBreakerConfig {
            failure_threshold: 1,
            open_cooldown: Duration::from_millis(20),
            half_open_max_probes: 2,
            call_timeout: Duration::from_secs(2),
        });
        let _: Result<(), _> = cb.call(async { Err("down") }, |_| true).await;
        tokio::time::sleep(Duration::from_millis(30)).await;

        let p1_started = Arc::new(Notify::new());
        let p2_started = Arc::new(Notify::new());
        let (p1_tx, p1_rx) = oneshot::channel::<Result<&str, &str>>();
        let (p2_tx, p2_rx) = oneshot::channel::<Result<&str, &str>>();

        let cb1 = cb.clone();
        let s1 = Arc::clone(&p1_started);
        let h1 = tokio::spawn(async move {
            cb1.call(
                async move {
                    s1.notify_one();
                    p1_rx.await.expect("p1")
                },
                |_| true,
            )
            .await
        });
        p1_started.notified().await;

        let cb2 = cb.clone();
        let s2 = Arc::clone(&p2_started);
        let h2 = tokio::spawn(async move {
            cb2.call(
                async move {
                    s2.notify_one();
                    p2_rx.await.expect("p2")
                },
                |_| true,
            )
            .await
        });
        p2_started.notified().await;

        // Probe 1 fails and re-opens the circuit (advancing generation).
        p1_tx.send(Err("still-broken")).expect("send p1");
        assert_eq!(
            h1.await.expect("join 1"),
            Err(CircuitError::Inner("still-broken"))
        );
        assert_eq!(cb.state(), CircuitState::Open);

        // Probe 2 from the superseded HalfOpen generation then succeeds -> must NOT close Open circuit.
        p2_tx.send(Ok("late-ok")).expect("send p2");
        assert_eq!(h2.await.expect("join 2"), Ok("late-ok"));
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
        let started = Arc::new(Notify::new());
        let (release_tx, release_rx) = oneshot::channel::<()>();
        let cb1 = cb.clone();
        let started_clone = Arc::clone(&started);
        let probe = tokio::spawn(async move {
            cb1.call(
                async move {
                    started_clone.notify_one();
                    let _ = release_rx.await;
                    Ok::<_, &str>("recovered")
                },
                |_| true,
            )
            .await
        });
        started.notified().await;
        let concurrent: Result<(), CircuitError<&str>> = cb.call(async { Ok(()) }, |_| true).await;
        assert_eq!(concurrent, Err(CircuitError::Open));

        release_tx.send(()).expect("release");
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

        let started = Arc::new(Notify::new());
        let cb_clone = cb.clone();
        let started_clone = Arc::clone(&started);
        let handle = tokio::spawn(async move {
            let _: Result<(), CircuitError<&str>> = cb_clone
                .call(
                    async move {
                        started_clone.notify_one();
                        std::future::pending::<Result<(), &str>>().await
                    },
                    |_| true,
                )
                .await;
        });
        started.notified().await;
        handle.abort();
        let _ = handle.await;

        // Probe slot was released on drop, so a subsequent probe succeeds and closes the circuit.
        let r: Result<&str, CircuitError<&str>> = cb.call(async { Ok("ok") }, |_| true).await;
        assert_eq!(r, Ok("ok"));
        assert_eq!(cb.state(), CircuitState::Closed);
    }

    #[tokio::test]
    async fn registry_isolates_psps_preserves_failure_streaks_and_bounds_memory() {
        let reg = PspCircuitRegistry::new(CircuitBreakerConfig {
            failure_threshold: 2,
            open_cooldown: Duration::from_secs(60),
            half_open_max_probes: 1,
            call_timeout: Duration::from_millis(50),
        });

        // Open one PSP and leave a second PSP with 1/2 failures (dirty Closed).
        let bad = reg.for_psp("FAILDEFFXXX");
        for _ in 0..2 {
            let _: Result<(), _> = bad.call(async { Err("down") }, |_| true).await;
        }
        let dirty = reg.for_psp("FLAKYESBXXX");
        let _: Result<(), _> = dirty.call(async { Err("blip") }, |_| true).await;
        assert_eq!(reg.for_psp("FAILDEFFXXX").state(), CircuitState::Open);
        assert!(!reg.for_psp("FLAKYESBXXX").is_clean_closed());
        assert!(reg.for_psp("CAIXESBBXXX").is_clean_closed());

        // Fill beyond MAX_TRACKED_PSPS to exercise clean-entry pruning.
        for i in 0..=MAX_TRACKED_PSPS {
            let _ = reg.for_psp(&format!("BANK{i:04}XXX"));
        }
        // Open PSP and dirty Closed PSP must both survive pruning.
        assert_eq!(reg.for_psp("FAILDEFFXXX").state(), CircuitState::Open);
        let _: Result<(), _> = reg
            .for_psp("FLAKYESBXXX")
            .call(async { Err("blip2") }, |_| true)
            .await;
        assert_eq!(reg.for_psp("FLAKYESBXXX").state(), CircuitState::Open);

        // Also exercise the all-open fallback cap.
        for i in 0..MAX_TRACKED_PSPS {
            let cb = reg.for_psp(&format!("OPEN{i:04}XXX"));
            for _ in 0..2 {
                let _: Result<(), _> = cb.call(async { Err("down") }, |_| true).await;
            }
        }
        let overflow = reg.for_psp("OVERFLOWXXX");
        assert_eq!(overflow.state(), CircuitState::Closed);
    }
}
