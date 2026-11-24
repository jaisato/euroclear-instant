//! CLI / Kubernetes CronJob entrypoint for `sanctions-screener`.
//!
//! Connects to PostgreSQL and Redis, executes one screening cycle (daily or
//! intraday ETag/SHA-256 refresh), batch-inserts the append-only audit trail
//! via `UNNEST`, logs structured JSON results, and exits non-zero on failure.

use sanctions_screener::{
    AuditStore, BoxFuture, CompletedRun, EmbeddedSampleFeed, LastRunMetadata,
    config::Config,
    engine::{CustomerAccount, ScreeningOutcome},
    feed::{FeedSource, build_feed_source},
    redis_pub::RedisPublisher,
    run_screening,
};
use std::{
    process::ExitCode,
    sync::Arc,
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::sync::Mutex;
use tokio_postgres::{Client, NoTls};
use tracing_subscriber::EnvFilter;
use uuid::Uuid;
use vop_core::MatchingRules;

struct PostgresAuditStore {
    client: Arc<Mutex<Client>>,
    timeout: Duration,
}

impl AuditStore for PostgresAuditStore {
    fn last_completed_run<'a>(
        &'a self,
        source_uri: &'a str,
    ) -> BoxFuture<'a, Result<Option<LastRunMetadata>, String>> {
        let client = Arc::clone(&self.client);
        let uri = source_uri.to_owned();
        let timeout = self.timeout;
        Box::pin(async move {
            let fut = async move {
                let guard = client.lock().await;
                let row = guard
                    .query_opt(
                        "SELECT id, source_etag, source_sha256,
                                COALESCE(completed_at, started_at), accounts_screened
                           FROM sanctions_runs
                          WHERE status = 'completed'
                            AND source_uri = $1
                          ORDER BY completed_at DESC NULLS LAST, started_at DESC
                          LIMIT 1",
                        &[&uri],
                    )
                    .await
                    .map_err(|e| e.to_string())?;
                Ok(row.map(|r| {
                    let completed: SystemTime = r.get(3);
                    let completed_at_unix = completed
                        .duration_since(UNIX_EPOCH)
                        .map_or(0, |d| d.as_secs());
                    let screened: i32 = r.get(4);
                    LastRunMetadata {
                        run_id: r.get(0),
                        etag: r.get(1),
                        sha256: r.get(2),
                        completed_at_unix,
                        accounts_screened: usize::try_from(screened).unwrap_or(0),
                    }
                }))
            };
            tokio::time::timeout(timeout, fut)
                .await
                .map_err(|_| "postgres query timed out".to_owned())?
        })
    }

    fn has_unscreened_accounts(&self, last_run_id: Uuid) -> BoxFuture<'_, Result<bool, String>> {
        let client = Arc::clone(&self.client);
        let timeout = self.timeout;
        Box::pin(async move {
            let fut = async move {
                let guard = client.lock().await;
                let row = guard
                    .query_one(
                        "SELECT EXISTS (
                             SELECT 1
                               FROM accounts a
                              WHERE a.kind = 'customer'
                                AND NOT EXISTS (
                                    SELECT 1
                                      FROM sanctions_audit s
                                     WHERE s.run_id = $1
                                       AND s.account_id = a.id
                                )
                         )",
                        &[&last_run_id],
                    )
                    .await
                    .map_err(|e| e.to_string())?;
                let exists: bool = row.get(0);
                Ok(exists)
            };
            tokio::time::timeout(timeout, fut)
                .await
                .map_err(|_| "postgres query timed out".to_owned())?
        })
    }

    fn list_customer_accounts(&self) -> BoxFuture<'_, Result<Vec<CustomerAccount>, String>> {
        let client = Arc::clone(&self.client);
        let timeout = self.timeout;
        Box::pin(async move {
            let fut = async move {
                let guard = client.lock().await;
                let rows = guard
                    .query(
                        "SELECT id, iban, holder_name
                           FROM accounts
                          WHERE kind = 'customer'
                          ORDER BY created_at ASC",
                        &[],
                    )
                    .await
                    .map_err(|e| e.to_string())?;
                Ok(rows
                    .into_iter()
                    .map(|r| CustomerAccount {
                        id: r.get(0),
                        iban: r.get(1),
                        holder_name: r.get(2),
                        // Authoritative party_type is not stored in `accounts`;
                        // screen against both person and enterprise sanction entries.
                        party_type: None,
                    })
                    .collect())
            };
            tokio::time::timeout(timeout, fut)
                .await
                .map_err(|_| "postgres query timed out".to_owned())?
        })
    }

    fn record_run<'a>(
        &'a self,
        run: &'a CompletedRun,
        outcomes: &'a [ScreeningOutcome],
    ) -> BoxFuture<'a, Result<(), String>> {
        let client = Arc::clone(&self.client);
        let timeout = self.timeout;
        Box::pin(async move {
            let fut = async move {
                let mut guard = client.lock().await;
                let tx = guard.transaction().await.map_err(|e| e.to_string())?;

                let entries = i32::try_from(run.entries_count).unwrap_or(i32::MAX);
                let screened = i32::try_from(run.accounts_screened).unwrap_or(i32::MAX);
                let hits = i32::try_from(run.hits_count).unwrap_or(i32::MAX);

                tx.execute(
                    "INSERT INTO sanctions_runs (
                         id, source_uri, source_etag, source_sha256,
                         entries_count, accounts_screened, hits_count, status,
                         started_at, completed_at
                     )
                     VALUES ($1, $2, $3, $4, $5, $6, $7, $8::text::sanctions_run_status, $9, now())",
                    &[
                        &run.id,
                        &run.source_uri,
                        &run.source_etag,
                        &run.source_sha256,
                        &entries,
                        &screened,
                        &hits,
                        &run.status,
                        &run.started_at,
                    ],
                )
                .await
                .map_err(|e| e.to_string())?;

                // Batch insert audit rows via UNNEST (avoids N+1 round trips).
                for chunk in outcomes.chunks(500) {
                    let account_ids: Vec<Uuid> = chunk.iter().map(|o| o.account_id).collect();
                    let iban_hashes: Vec<&str> =
                        chunk.iter().map(|o| o.iban_hash.as_str()).collect();
                    let decisions: Vec<&str> = chunk.iter().map(|o| o.decision.pg_enum()).collect();
                    let entry_ids: Vec<&str> =
                        chunk.iter().map(|o| o.matched_entry_id.as_str()).collect();
                    let names: Vec<&str> = chunk.iter().map(|o| o.matched_name.as_str()).collect();
                    let scores: Vec<f64> = chunk.iter().map(|o| o.score).collect();

                    tx.execute(
                        "INSERT INTO sanctions_audit (
                             run_id, account_id, iban_hash, decision,
                             matched_entry_id, matched_name, score
                         )
                         SELECT $1, a, h, d::sanctions_decision, e, n, s
                           FROM UNNEST($2::uuid[], $3::text[], $4::text[], $5::text[], $6::text[], $7::float8[])
                             AS t(a, h, d, e, n, s)",
                        &[
                            &run.id,
                            &account_ids,
                            &iban_hashes,
                            &decisions,
                            &entry_ids,
                            &names,
                            &scores,
                        ],
                    )
                    .await
                    .map_err(|e| e.to_string())?;
                }

                tx.commit().await.map_err(|e| e.to_string())
            };
            tokio::time::timeout(timeout, fut)
                .await
                .map_err(|_| "postgres transaction timed out".to_owned())?
        })
    }
}

#[tokio::main]
async fn main() -> Result<ExitCode, Box<dyn std::error::Error>> {
    tracing_subscriber::fmt()
        .json()
        .with_env_filter(
            EnvFilter::try_from_default_env().unwrap_or_else(|_| EnvFilter::new("info")),
        )
        .init();

    let cfg = Config::from_env(|k| std::env::var(k).ok())?;
    let rules = match cfg.rules_path.as_deref() {
        None => MatchingRules::embedded_default(),
        Some(path) => MatchingRules::from_toml(&std::fs::read_to_string(path)?)?,
    };

    let (pg_client, pg_conn) = tokio::time::timeout(
        cfg.io_timeout,
        tokio_postgres::connect(&cfg.database_url, NoTls),
    )
    .await
    .map_err(|_| "postgres connect timed out")??;
    tokio::spawn(async move {
        if let Err(err) = pg_conn.await {
            tracing::error!(%err, "postgres connection error");
        }
    });

    let store = PostgresAuditStore {
        client: Arc::new(Mutex::new(pg_client)),
        timeout: cfg.io_timeout,
    };
    let publisher = RedisPublisher::from_url(&cfg.redis_url, cfg.io_timeout)?;

    let feed: Box<dyn FeedSource> = match cfg.feed_url.as_deref() {
        None => Box::new(EmbeddedSampleFeed),
        Some(url) => build_feed_source(url, cfg.io_timeout)?,
    };

    let report = run_screening(
        feed.as_ref(),
        &store,
        &publisher,
        &rules,
        cfg.ttl_secs,
        cfg.force_refresh,
    )
    .await?;

    tracing::info!(
        run_id = %report.run_id,
        skipped = report.skipped,
        entries = report.entries_count,
        screened = report.accounts_screened,
        blocked = report.blocked_count,
        review = report.review_count,
        "sanctions pre-screening cycle finished"
    );

    Ok(ExitCode::SUCCESS)
}
