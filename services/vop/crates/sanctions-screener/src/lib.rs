//! Batch EU Consolidated Financial Sanctions pre-screening orchestrator
//! (Regulation (EU) 2024/886 Art. 5d).
//!
//! Fetches the EU sanctions XML feed (with intraday ETag / SHA-256 skip),
//! screens every customer account symmetrically reusing `vop-core`, publishes
//! the resulting `sanc:{sha256(iban)}` directory to Redis for `<1 ms`
//! payment-path lookups, and writes an append-only audit trail to PostgreSQL.
//!
//! Safety against silent TTL expiry & newly onboarded accounts:
//! - Even if the EU feed is unchanged, the job forces a full re-screen and
//!   Redis TTL refresh whenever:
//!   1. `force_refresh` is `true`, OR
//!   2. The previous completed run is older than `ttl_secs / 2` (so `BLOCKED`
//!      keys never expire over a quiet weekend/holiday), OR
//!   3. Any customer account exists that was not audited in the last completed
//!      run (newly onboarded accounts are never left unscreened).

pub mod config;
pub mod engine;
pub mod feed;
pub mod parser;
pub mod redis_pub;

use crate::{
    engine::{
        CustomerAccount, DirectoryRecord, SanctionsDecision, ScreeningOutcome, screen_account,
    },
    feed::{FeedError, FeedOutcome, FeedSource, sha256_hex},
    parser::{ParseError, SAMPLE_EU_SANCTIONS_XML, parse_eu_sanctions_xml},
};
use std::{
    future::Future,
    pin::Pin,
    time::{SystemTime, UNIX_EPOCH},
};
use uuid::Uuid;
use vop_core::MatchingRules;

/// Metadata of the most recent completed screening run for a given feed URI.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LastRunMetadata {
    /// Run UUID of the last completed run.
    pub run_id: Uuid,
    /// Upstream `ETag` recorded on the last completed run.
    pub etag: String,
    /// SHA-256 hex digest of the last processed XML feed.
    pub sha256: String,
    /// Completion timestamp in Unix epoch seconds (used to enforce TTL renewal).
    pub completed_at_unix: u64,
    /// Number of customer accounts audited in that run.
    pub accounts_screened: usize,
}

/// Summary returned by [`run_screening`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RunReport {
    /// Unique identifier for this screening run.
    pub run_id: Uuid,
    /// `true` when the feed was unchanged, TTL was fresh, and no new accounts existed.
    pub skipped: bool,
    /// Number of EU sanctions entries parsed (`0` when skipped).
    pub entries_count: usize,
    /// Number of customer accounts screened (`0` when skipped).
    pub accounts_screened: usize,
    /// Number of `BLOCKED` accounts found.
    pub blocked_count: usize,
    /// Number of `REVIEW` accounts found.
    pub review_count: usize,
}

/// Errors produced by [`run_screening`].
#[derive(Debug, thiserror::Error)]
pub enum ScreenerError {
    /// Failed to fetch the sanctions XML feed.
    #[error("feed error: {0}")]
    Feed(#[from] FeedError),
    /// Failed to parse the sanctions XML feed.
    #[error("parse error: {0}")]
    Parse(#[from] ParseError),
    /// Failed to read customer accounts or write audit rows.
    #[error("audit/portfolio store error: {0}")]
    Store(String),
    /// Failed to publish the pre-screened directory to Redis.
    #[error("directory publish error: {0}")]
    Publish(String),
}

/// Boxed future helper for async repository traits.
pub type BoxFuture<'a, T> = Pin<Box<dyn Future<Output = T> + Send + 'a>>;

/// Persistence contract for loading customer accounts and auditing runs.
pub trait AuditStore: Send + Sync {
    /// Returns metadata of the most recent `completed` run for `source_uri`.
    fn last_completed_run<'a>(
        &'a self,
        source_uri: &'a str,
    ) -> BoxFuture<'a, Result<Option<LastRunMetadata>, String>>;

    /// Returns `true` if any customer account is missing from `sanctions_audit`
    /// for `last_run_id` (newly onboarded account requiring screening).
    fn has_unscreened_accounts(&self, last_run_id: Uuid) -> BoxFuture<'_, Result<bool, String>>;

    /// Loads all customer accounts to be screened.
    fn list_customer_accounts(&self) -> BoxFuture<'_, Result<Vec<CustomerAccount>, String>>;

    /// Persists a completed, skipped, or failed run and its per-account audit rows.
    fn record_run<'a>(
        &'a self,
        run: &'a CompletedRun,
        outcomes: &'a [ScreeningOutcome],
    ) -> BoxFuture<'a, Result<(), String>>;
}

/// Completed, skipped, or failed run metadata persisted to `sanctions_runs`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CompletedRun {
    /// Run UUID.
    pub id: Uuid,
    /// Feed source URI.
    pub source_uri: String,
    /// Feed ETag.
    pub source_etag: String,
    /// Feed SHA-256 hex digest (`0` x 64 when failed before download).
    pub source_sha256: String,
    /// Number of parsed EU sanctions entities.
    pub entries_count: usize,
    /// Number of customer accounts screened.
    pub accounts_screened: usize,
    /// Total hits (`blocked + review`).
    pub hits_count: usize,
    /// PostgreSQL enum status (`completed`, `skipped`, or `failed`).
    pub status: &'static str,
    /// Timestamp when the screening cycle started.
    pub started_at: SystemTime,
}

/// Publishes pre-screened `sanc:{iban_hash}` records to the fast lookup cache.
pub trait DirectorySink: Send + Sync {
    /// Publishes `(iban_hash, DirectoryRecord)` pairs with `ttl_secs`.
    fn publish<'a>(
        &'a self,
        records: &'a [(String, DirectoryRecord)],
        ttl_secs: u64,
    ) -> BoxFuture<'a, Result<usize, String>>;
}

impl DirectorySink for redis_pub::RedisPublisher {
    fn publish<'a>(
        &'a self,
        records: &'a [(String, DirectoryRecord)],
        ttl_secs: u64,
    ) -> BoxFuture<'a, Result<usize, String>> {
        Box::pin(async move {
            self.publish_batch(records, ttl_secs)
                .await
                .map_err(|e| e.to_string())
        })
    }
}

/// Embedded offline feed backed by [`SAMPLE_EU_SANCTIONS_XML`].
#[derive(Debug, Clone, Copy, Default)]
pub struct EmbeddedSampleFeed;

impl FeedSource for EmbeddedSampleFeed {
    fn uri(&self) -> &str {
        "embedded://eu-sanctions-sample.xml"
    }

    fn fetch<'a>(
        &'a self,
        _last_etag: Option<&'a str>,
        last_sha256: Option<&'a str>,
        force: bool,
    ) -> feed::FeedFuture<'a> {
        let prev = last_sha256.map(ToOwned::to_owned);
        Box::pin(async move {
            let sha256 = sha256_hex(SAMPLE_EU_SANCTIONS_XML);
            if !force && prev.as_deref() == Some(sha256.as_str()) {
                return Ok(FeedOutcome::NotModified);
            }
            Ok(FeedOutcome::Fetched {
                bytes: SAMPLE_EU_SANCTIONS_XML.to_vec(),
                etag: String::new(),
                sha256,
            })
        })
    }
}

/// Executes one complete pre-screening cycle:
/// 1. Check previous completed run for `feed.uri()` (TTL freshness + new accounts).
/// 2. Fetch the EU sanctions XML feed (skipping only if unchanged, TTL fresh,
///    no unscreened accounts exist, and `!force_refresh`).
/// 3. Parse the XML feed and load all customer accounts.
/// 4. Screen every account symmetrically using `vop-core`.
/// 5. Publish all `sanc:{iban_hash}` entries to Redis BEFORE committing the
///    completed audit record; record a `failed` run row if feed/parse/publish
///    fails so compliance always has an audit trail.
pub async fn run_screening(
    feed: &dyn FeedSource,
    store: &dyn AuditStore,
    sink: &dyn DirectorySink,
    rules: &MatchingRules,
    ttl_secs: u64,
    force_refresh: bool,
) -> Result<RunReport, ScreenerError> {
    let run_id = Uuid::new_v4();
    let started_at = SystemTime::now();
    let now_unix = started_at
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_secs());

    let last = store
        .last_completed_run(feed.uri())
        .await
        .map_err(ScreenerError::Store)?;

    let mut must_refresh = force_refresh;
    if !must_refresh && let Some(ref prev) = last {
        let ttl_half = (ttl_secs / 2).max(1);
        let age = now_unix.saturating_sub(prev.completed_at_unix);
        must_refresh = age >= ttl_half
            || store
                .has_unscreened_accounts(prev.run_id)
                .await
                .map_err(ScreenerError::Store)?;
    }

    let outcome = match feed
        .fetch(
            last.as_ref().map(|r| r.etag.as_str()),
            last.as_ref().map(|r| r.sha256.as_str()),
            must_refresh,
        )
        .await
    {
        Ok(o) => o,
        Err(err) => {
            record_failed(store, run_id, feed.uri(), "", &"0".repeat(64), started_at).await;
            return Err(ScreenerError::Feed(err));
        }
    };

    let (bytes, etag, sha256) = match outcome {
        FeedOutcome::NotModified => {
            let (prev_etag, prev_sha) =
                last.map_or_else(|| (String::new(), "0".repeat(64)), |m| (m.etag, m.sha256));
            let skipped_run = CompletedRun {
                id: run_id,
                source_uri: feed.uri().to_owned(),
                source_etag: prev_etag,
                source_sha256: prev_sha,
                entries_count: 0,
                accounts_screened: 0,
                hits_count: 0,
                status: "skipped",
                started_at,
            };
            store
                .record_run(&skipped_run, &[])
                .await
                .map_err(ScreenerError::Store)?;
            return Ok(RunReport {
                run_id,
                skipped: true,
                entries_count: 0,
                accounts_screened: 0,
                blocked_count: 0,
                review_count: 0,
            });
        }
        FeedOutcome::Fetched {
            bytes,
            etag,
            sha256,
        } => (bytes, etag, sha256),
    };

    let list = match parse_eu_sanctions_xml(&bytes) {
        Ok(l) => l,
        Err(err) => {
            record_failed(store, run_id, feed.uri(), &etag, &sha256, started_at).await;
            return Err(ScreenerError::Parse(err));
        }
    };

    let accounts = store
        .list_customer_accounts()
        .await
        .map_err(ScreenerError::Store)?;

    let mut outcomes = Vec::with_capacity(accounts.len());
    let mut cache_records = Vec::with_capacity(accounts.len());
    let mut blocked_count = 0usize;
    let mut review_count = 0usize;

    for account in &accounts {
        let res = screen_account(account, &list.entries, rules);
        match res.decision {
            SanctionsDecision::Blocked => blocked_count += 1,
            SanctionsDecision::Review => review_count += 1,
            SanctionsDecision::Clear => {}
        }
        cache_records.push((
            res.iban_hash.clone(),
            DirectoryRecord {
                decision: res.decision,
                run_id,
                matched_entry_id: res.matched_entry_id.clone(),
                screened_at_unix: now_unix,
            },
        ));
        outcomes.push(res);
    }

    if let Err(err) = sink.publish(&cache_records, ttl_secs).await {
        record_failed(store, run_id, feed.uri(), &etag, &sha256, started_at).await;
        return Err(ScreenerError::Publish(err));
    }

    let completed = CompletedRun {
        id: run_id,
        source_uri: feed.uri().to_owned(),
        source_etag: etag,
        source_sha256: sha256,
        entries_count: list.entries.len(),
        accounts_screened: accounts.len(),
        hits_count: blocked_count + review_count,
        status: "completed",
        started_at,
    };
    store
        .record_run(&completed, &outcomes)
        .await
        .map_err(ScreenerError::Store)?;

    Ok(RunReport {
        run_id,
        skipped: false,
        entries_count: list.entries.len(),
        accounts_screened: accounts.len(),
        blocked_count,
        review_count,
    })
}

async fn record_failed(
    store: &dyn AuditStore,
    run_id: Uuid,
    source_uri: &str,
    etag: &str,
    sha256: &str,
    started_at: SystemTime,
) {
    let failed = CompletedRun {
        id: run_id,
        source_uri: source_uri.to_owned(),
        source_etag: etag.to_owned(),
        source_sha256: sha256.to_owned(),
        entries_count: 0,
        accounts_screened: 0,
        hits_count: 0,
        status: "failed",
        started_at,
    };
    let _ = store.record_run(&failed, &[]).await;
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{
        collections::{HashMap, HashSet},
        sync::{Arc, Mutex},
    };

    #[derive(Default)]
    struct MemoryStore {
        accounts: Mutex<Vec<CustomerAccount>>,
        runs: Mutex<Vec<(CompletedRun, u64)>>,
        audited_by_run: Mutex<HashMap<Uuid, HashSet<Uuid>>>,
        audits: Mutex<Vec<ScreeningOutcome>>,
    }

    impl AuditStore for MemoryStore {
        fn last_completed_run<'a>(
            &'a self,
            source_uri: &'a str,
        ) -> BoxFuture<'a, Result<Option<LastRunMetadata>, String>> {
            let last = self
                .runs
                .lock()
                .expect("lock")
                .iter()
                .rev()
                .find(|(r, _)| r.status == "completed" && r.source_uri == source_uri)
                .map(|(r, completed_at)| LastRunMetadata {
                    run_id: r.id,
                    etag: r.source_etag.clone(),
                    sha256: r.source_sha256.clone(),
                    completed_at_unix: *completed_at,
                    accounts_screened: r.accounts_screened,
                });
            Box::pin(async move { Ok(last) })
        }

        fn has_unscreened_accounts(
            &self,
            last_run_id: Uuid,
        ) -> BoxFuture<'_, Result<bool, String>> {
            let accounts = self.accounts.lock().expect("lock");
            let audited = self.audited_by_run.lock().expect("lock");
            let seen = audited.get(&last_run_id);
            let unscreened = accounts
                .iter()
                .any(|a| seen.is_none_or(|set| !set.contains(&a.id)));
            Box::pin(async move { Ok(unscreened) })
        }

        fn list_customer_accounts(&self) -> BoxFuture<'_, Result<Vec<CustomerAccount>, String>> {
            let accs = self.accounts.lock().expect("lock").clone();
            Box::pin(async move { Ok(accs) })
        }

        fn record_run<'a>(
            &'a self,
            run: &'a CompletedRun,
            outcomes: &'a [ScreeningOutcome],
        ) -> BoxFuture<'a, Result<(), String>> {
            let now = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .map_or(0, |d| d.as_secs());
            self.runs.lock().expect("lock").push((run.clone(), now));
            let ids: HashSet<Uuid> = outcomes.iter().map(|o| o.account_id).collect();
            self.audited_by_run
                .lock()
                .expect("lock")
                .insert(run.id, ids);
            self.audits
                .lock()
                .expect("lock")
                .extend(outcomes.iter().cloned());
            Box::pin(async { Ok(()) })
        }
    }

    #[derive(Default)]
    struct MemorySink {
        written: Mutex<HashMap<String, DirectoryRecord>>,
        fail_next: Mutex<bool>,
    }

    impl DirectorySink for MemorySink {
        fn publish<'a>(
            &'a self,
            records: &'a [(String, DirectoryRecord)],
            _ttl_secs: u64,
        ) -> BoxFuture<'a, Result<usize, String>> {
            if *self.fail_next.lock().expect("lock") {
                return Box::pin(async { Err("redis down".into()) });
            }
            let mut map = self.written.lock().expect("lock");
            for (h, rec) in records {
                map.insert(h.clone(), rec.clone());
            }
            let n = records.len();
            Box::pin(async move { Ok(n) })
        }
    }

    #[tokio::test]
    async fn screening_handles_skip_new_accounts_ttl_renewal_and_failed_audit() {
        let store = MemoryStore {
            accounts: Mutex::new(vec![
                CustomerAccount {
                    id: Uuid::new_v4(),
                    iban: "DE89370400440532013000".into(),
                    holder_name: "Hans-Jürgen Weiß".into(),
                    party_type: None,
                },
                CustomerAccount {
                    id: Uuid::new_v4(),
                    iban: "ES7921000813610123456789".into(),
                    holder_name: "Alejandra Núñez".into(),
                    party_type: None,
                },
                CustomerAccount {
                    id: Uuid::new_v4(),
                    iban: "ES9121000418450200051332".into(),
                    holder_name: "Meridian Maritime".into(),
                    party_type: None,
                },
                CustomerAccount {
                    id: Uuid::new_v4(),
                    iban: "NL91ABNA0417164300".into(),
                    holder_name: "María García López".into(),
                    party_type: None,
                },
            ]),
            ..Default::default()
        };
        let sink = Arc::new(MemorySink::default());
        let rules = MatchingRules::embedded_default();

        // 1. Initial daily run screens all 4 accounts (including suffix-less "Meridian Maritime").
        let r1 = run_screening(
            &EmbeddedSampleFeed,
            &store,
            sink.as_ref(),
            &rules,
            172_800,
            false,
        )
        .await
        .expect("run 1");
        assert!(!r1.skipped);
        assert_eq!(r1.entries_count, 6);
        assert_eq!(r1.accounts_screened, 4);
        assert_eq!(r1.blocked_count, 2);
        assert_eq!(r1.review_count, 1);

        // 2. Immediate intraday run with same feed + no new accounts skips cleanly.
        let r2 = run_screening(
            &EmbeddedSampleFeed,
            &store,
            sink.as_ref(),
            &rules,
            172_800,
            false,
        )
        .await
        .expect("run 2");
        assert!(r2.skipped);
        assert_eq!(store.runs.lock().expect("lock")[1].0.status, "skipped");

        // 3. Onboarding a new account forces refresh even when the feed SHA-256 is unchanged!
        store.accounts.lock().expect("lock").push(CustomerAccount {
            id: Uuid::new_v4(),
            iban: "FR7630006000011234567890189".into(),
            holder_name: "Nordstern Tech".into(),
            party_type: None,
        });
        let r3 = run_screening(
            &EmbeddedSampleFeed,
            &store,
            sink.as_ref(),
            &rules,
            172_800,
            false,
        )
        .await
        .expect("run 3");
        assert!(!r3.skipped);
        assert_eq!(r3.accounts_screened, 5);
        assert_eq!(r3.blocked_count, 3);

        // 4. Stale last completed run (>= ttl/2 old) also forces TTL renewal even if feed unchanged!
        if let Some(last) = store.runs.lock().expect("lock").last_mut() {
            last.1 = last.1.saturating_sub(100_000);
        }
        let r4 = run_screening(
            &EmbeddedSampleFeed,
            &store,
            sink.as_ref(),
            &rules,
            172_800,
            false,
        )
        .await
        .expect("run 4 ttl refresh");
        assert!(!r4.skipped);
        assert_eq!(r4.accounts_screened, 5);

        // 5. Publish failure records a 'failed' audit row in sanctions_runs.
        *sink.fail_next.lock().expect("lock") = true;
        let err = run_screening(
            &EmbeddedSampleFeed,
            &store,
            sink.as_ref(),
            &rules,
            172_800,
            true,
        )
        .await
        .expect_err("must fail on publish error");
        assert!(matches!(err, ScreenerError::Publish(_)));
        assert_eq!(
            store
                .runs
                .lock()
                .expect("lock")
                .last()
                .expect("row")
                .0
                .status,
            "failed"
        );
    }
}
