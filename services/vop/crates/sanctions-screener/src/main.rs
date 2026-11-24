//! CLI / Kubernetes CronJob entrypoint for `sanctions-screener`.
//!
//! Connects to PostgreSQL and Redis, executes one screening cycle (daily or
//! intraday ETag/SHA-256 refresh), logs structured JSON results, and exits
//! non-zero on failure.

use sanctions_screener::{
    AuditStore, BoxFuture, CompletedRun, EmbeddedSampleFeed, LastRunMetadata,
    config::Config,
    engine::{CustomerAccount, ScreeningOutcome},
    feed::{FeedSource, FileFeedSource, HttpFeedSource},
    infer_party_type,
    redis_pub::RedisPublisher,
    run_screening,
};
use std::{path::PathBuf, process::ExitCode, sync::Arc};
use tokio::sync::Mutex;
use tokio_postgres::{Client, NoTls};
use tracing_subscriber::EnvFilter;
use uuid::Uuid;
use vop_core::MatchingRules;

struct PostgresAuditStore {
    client: Arc<Mutex<Client>>,
}

impl AuditStore for PostgresAuditStore {
    fn last_completed_run(&self) -> BoxFuture<'_, Result<Option<LastRunMetadata>, String>> {
        let client = Arc::clone(&self.client);
        Box::pin(async move {
            let guard = client.lock().await;
            let row = guard
                .query_opt(
                    "SELECT source_etag, source_sha256
                       FROM sanctions_runs
                      WHERE status = 'completed'
                      ORDER BY started_at DESC
                      LIMIT 1",
                    &[],
                )
                .await
                .map_err(|e| e.to_string())?;
            Ok(row.map(|r| LastRunMetadata {
                etag: r.get(0),
                sha256: r.get(1),
            }))
        })
    }

    fn list_customer_accounts(&self) -> BoxFuture<'_, Result<Vec<CustomerAccount>, String>> {
        let client = Arc::clone(&self.client);
        Box::pin(async move {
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
                .map(|r| {
                    let id: Uuid = r.get(0);
                    let iban: String = r.get(1);
                    let holder_name: String = r.get(2);
                    let party_type = infer_party_type(&holder_name);
                    CustomerAccount {
                        id,
                        iban,
                        holder_name,
                        party_type,
                    }
                })
                .collect())
        })
    }

    fn record_run<'a>(
        &'a self,
        run: &'a CompletedRun,
        outcomes: &'a [ScreeningOutcome],
    ) -> BoxFuture<'a, Result<(), String>> {
        let client = Arc::clone(&self.client);
        Box::pin(async move {
            let mut guard = client.lock().await;
            let tx = guard.transaction().await.map_err(|e| e.to_string())?;

            let entries = i32::try_from(run.entries_count).unwrap_or(i32::MAX);
            let screened = i32::try_from(run.accounts_screened).unwrap_or(i32::MAX);
            let hits = i32::try_from(run.hits_count).unwrap_or(i32::MAX);

            tx.execute(
                "INSERT INTO sanctions_runs (
                     id, source_uri, source_etag, source_sha256,
                     entries_count, accounts_screened, hits_count, status, completed_at
                 )
                 VALUES ($1, $2, $3, $4, $5, $6, $7, $8::text::sanctions_run_status, now())",
                &[
                    &run.id,
                    &run.source_uri,
                    &run.source_etag,
                    &run.source_sha256,
                    &entries,
                    &screened,
                    &hits,
                    &run.status,
                ],
            )
            .await
            .map_err(|e| e.to_string())?;

            for out in outcomes {
                let dec = out.decision.pg_enum();
                tx.execute(
                    "INSERT INTO sanctions_audit (
                         run_id, account_id, iban_hash, decision,
                         matched_entry_id, matched_name, score
                     )
                     VALUES ($1, $2, $3, $4::text::sanctions_decision, $5, $6, $7)",
                    &[
                        &run.id,
                        &out.account_id,
                        &out.iban_hash,
                        &dec,
                        &out.matched_entry_id,
                        &out.matched_name,
                        &out.score,
                    ],
                )
                .await
                .map_err(|e| e.to_string())?;
            }

            tx.commit().await.map_err(|e| e.to_string())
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

    let (pg_client, pg_conn) = tokio_postgres::connect(&cfg.database_url, NoTls).await?;
    tokio::spawn(async move {
        if let Err(err) = pg_conn.await {
            tracing::error!(%err, "postgres connection error");
        }
    });

    let store = PostgresAuditStore {
        client: Arc::new(Mutex::new(pg_client)),
    };
    let publisher = RedisPublisher::from_url(&cfg.redis_url, cfg.io_timeout)?;

    let feed: Box<dyn FeedSource> = match cfg.feed_url.as_deref() {
        None => Box::new(EmbeddedSampleFeed),
        Some(url) if url.starts_with("http://") => {
            Box::new(HttpFeedSource::new(url, cfg.io_timeout)?)
        }
        Some(path) => Box::new(FileFeedSource::new(PathBuf::from(
            path.strip_prefix("file://").unwrap_or(path),
        ))),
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
