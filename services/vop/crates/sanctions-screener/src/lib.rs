//! Batch EU Consolidated Financial Sanctions pre-screening orchestrator
//! (Regulation (EU) 2024/886 Art. 5d).
//!
//! Fetches the EU sanctions XML feed (with intraday ETag / SHA-256 skip),
//! screens every customer account reusing `vop-core`, publishes the resulting
//! `sanc:{sha256(iban)}` directory to Redis for `<1 ms` payment-path lookups,
//! and writes an append-only audit trail to PostgreSQL.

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

/// Metadata of the most recent completed screening run (used for intraday
/// ETag / SHA-256 conditional refresh).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LastRunMetadata {
    /// Upstream `ETag` recorded on the last completed run.
    pub etag: String,
    /// SHA-256 hex digest of the last processed XML feed.
    pub sha256: String,
}

/// Summary returned by [`run_screening`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RunReport {
    /// Unique identifier for this screening run.
    pub run_id: Uuid,
    /// `true` when the feed was unchanged (HTTP 304 or identical SHA-256).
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
    /// Returns the ETag and SHA-256 of the most recent `completed` run, if any.
    fn last_completed_run(&self) -> BoxFuture<'_, Result<Option<LastRunMetadata>, String>>;

    /// Loads all customer accounts to be screened.
    fn list_customer_accounts(&self) -> BoxFuture<'_, Result<Vec<CustomerAccount>, String>>;

    /// Persists a completed (or skipped) run and its per-account audit rows.
    fn record_run<'a>(
        &'a self,
        run: &'a CompletedRun,
        outcomes: &'a [ScreeningOutcome],
    ) -> BoxFuture<'a, Result<(), String>>;
}

/// Completed or skipped run metadata persisted to `sanctions_runs`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CompletedRun {
    /// Run UUID.
    pub id: Uuid,
    /// Feed source URI.
    pub source_uri: String,
    /// Feed ETag.
    pub source_etag: String,
    /// Feed SHA-256 hex digest.
    pub source_sha256: String,
    /// Number of parsed EU sanctions entities.
    pub entries_count: usize,
    /// Number of customer accounts screened.
    pub accounts_screened: usize,
    /// Total hits (`blocked + review`).
    pub hits_count: usize,
    /// PostgreSQL enum status (`completed` or `skipped`).
    pub status: &'static str,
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
/// 1. Check previous completed run metadata (ETag / SHA-256).
/// 2. Fetch the EU sanctions XML feed (skipping if unchanged and `!force_refresh`).
/// 3. Parse the XML feed and load all customer accounts.
/// 4. Screen every account using `vop-core` matching rules.
/// 5. Publish all `sanc:{iban_hash}` entries to Redis BEFORE committing the
///    completed audit record so the fast cache is warm as soon as the run
///    reports completion.
pub async fn run_screening(
    feed: &dyn FeedSource,
    store: &dyn AuditStore,
    sink: &dyn DirectorySink,
    rules: &MatchingRules,
    ttl_secs: u64,
    force_refresh: bool,
) -> Result<RunReport, ScreenerError> {
    let run_id = Uuid::new_v4();
    let last = store
        .last_completed_run()
        .await
        .map_err(ScreenerError::Store)?;

    let outcome = feed
        .fetch(
            last.as_ref().map(|r| r.etag.as_str()),
            last.as_ref().map(|r| r.sha256.as_str()),
            force_refresh,
        )
        .await?;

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

    let list = parse_eu_sanctions_xml(&bytes)?;
    let accounts = store
        .list_customer_accounts()
        .await
        .map_err(ScreenerError::Store)?;

    let now_unix = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_secs());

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

    sink.publish(&cache_records, ttl_secs)
        .await
        .map_err(ScreenerError::Publish)?;

    let completed = CompletedRun {
        id: run_id,
        source_uri: feed.uri().to_owned(),
        source_etag: etag,
        source_sha256: sha256,
        entries_count: list.entries.len(),
        accounts_screened: accounts.len(),
        hits_count: blocked_count + review_count,
        status: "completed",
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

/// Infers [`vop_core::PartyType`] from a ledger account holder name when the
/// `accounts` table does not carry an explicit party-type column: legal-form
/// suffixes (`S.A.`, `S.L.`, `GmbH`, `Ltd`, `Lda`, ...) classify the account
/// as a legal entity.
#[must_use]
pub fn infer_party_type(holder_name: &str) -> vop_core::PartyType {
    let norm = vop_core::normalize_name(holder_name, vop_core::PartyType::LegalEntity);
    if norm.legal_form.is_some() {
        vop_core::PartyType::LegalEntity
    } else {
        vop_core::PartyType::NaturalPerson
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{
        collections::HashMap,
        sync::{Arc, Mutex},
    };
    use vop_core::PartyType;

    #[derive(Default)]
    struct MemoryStore {
        accounts: Vec<CustomerAccount>,
        runs: Mutex<Vec<CompletedRun>>,
        audits: Mutex<Vec<ScreeningOutcome>>,
    }

    impl AuditStore for MemoryStore {
        fn last_completed_run(&self) -> BoxFuture<'_, Result<Option<LastRunMetadata>, String>> {
            let last = self
                .runs
                .lock()
                .expect("lock")
                .iter()
                .rev()
                .find(|r| r.status == "completed")
                .map(|r| LastRunMetadata {
                    etag: r.source_etag.clone(),
                    sha256: r.source_sha256.clone(),
                });
            Box::pin(async move { Ok(last) })
        }

        fn list_customer_accounts(&self) -> BoxFuture<'_, Result<Vec<CustomerAccount>, String>> {
            let accs = self.accounts.clone();
            Box::pin(async move { Ok(accs) })
        }

        fn record_run<'a>(
            &'a self,
            run: &'a CompletedRun,
            outcomes: &'a [ScreeningOutcome],
        ) -> BoxFuture<'a, Result<(), String>> {
            self.runs.lock().expect("lock").push(run.clone());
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
    async fn end_to_end_screening_publishes_directory_audits_and_skips_unchanged_intraday_run() {
        let store = MemoryStore {
            accounts: vec![
                CustomerAccount {
                    id: Uuid::new_v4(),
                    iban: "DE89370400440532013000".into(),
                    holder_name: "Hans-Jürgen Weiß".into(),
                    party_type: PartyType::NaturalPerson,
                },
                CustomerAccount {
                    id: Uuid::new_v4(),
                    iban: "ES7921000813610123456789".into(),
                    holder_name: "Alejandra Núñez".into(),
                    party_type: PartyType::NaturalPerson,
                },
                CustomerAccount {
                    id: Uuid::new_v4(),
                    iban: "ES9121000418450200051332".into(),
                    holder_name: "Meridian Maritime Holdings S.A.".into(),
                    party_type: PartyType::LegalEntity,
                },
                CustomerAccount {
                    id: Uuid::new_v4(),
                    iban: "NL91ABNA0417164300".into(),
                    holder_name: "María García López".into(),
                    party_type: PartyType::NaturalPerson,
                },
            ],
            ..Default::default()
        };
        let sink = Arc::new(MemorySink::default());
        let rules = MatchingRules::embedded_default();

        // 1. Initial daily screening run processes all 4 accounts.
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
        assert_eq!(sink.written.lock().expect("lock").len(), 4);
        assert_eq!(store.audits.lock().expect("lock").len(), 4);

        // 2. Intraday run with identical feed hash skips cleanly and records a skipped run.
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
        assert_eq!(r2.accounts_screened, 0);
        assert_eq!(store.runs.lock().expect("lock").len(), 2);
        assert_eq!(store.runs.lock().expect("lock")[1].status, "skipped");

        // 3. Forced refresh re-screens even when SHA-256 is unchanged.
        let r3 = run_screening(
            &EmbeddedSampleFeed,
            &store,
            sink.as_ref(),
            &rules,
            172_800,
            true,
        )
        .await
        .expect("run 3");
        assert!(!r3.skipped);
        assert_eq!(r3.accounts_screened, 4);

        // 4. Publish error aborts before committing completed run.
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
        assert_eq!(store.runs.lock().expect("lock").len(), 3);
    }

    #[test]
    fn infers_party_type_from_legal_form_suffix() {
        assert_eq!(
            infer_party_type("Meridian Maritime Holdings S.A."),
            PartyType::LegalEntity
        );
        assert_eq!(
            infer_party_type("Nordstern Industrietechnik GmbH"),
            PartyType::LegalEntity
        );
        assert_eq!(
            infer_party_type("María García López"),
            PartyType::NaturalPerson
        );
    }
}
