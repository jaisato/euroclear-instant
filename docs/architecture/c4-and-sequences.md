# Architecture Diagrams (C4 & Sequence Flows)

This document describes EuroClear Instant across **C4 Levels 1–3** and the **three core transactional sequence flows** (happy-path SEPA Instant, 12 s receiving-bank timeout / uncertain-outcome protocol, and double-entry ACID hold lifecycle).

---

## C4 Level 1 — System Context

```mermaid
flowchart TB
  payer["Payer / Reviewer (Browser)"]
  ops["SRE / Operator (Cloudflare Access)"]
  eu_fsf["EU Financial Sanctions File (FSF XML Feed)"]
  s3["Hetzner Object Storage (S3 Backups & State)"]

  subgraph boundary["EuroClear Instant Platform (euroclear-instant.jasato.com)"]
    system["EuroClear Instant Engine (SEPA Instant + VoP + Ledger + Console)"]
  end

  payer -->|"HTTPS via Cloudflare WAF"| system
  ops -->|"HTTPS via Cloudflare Access"| system
  system -->|"Daily CronJob & optional intraday ETag XML fetch"| eu_fsf
  system -->|"Encrypted CNPG WAL & daily base backups"| s3
```

---

## C4 Level 2 — Containers

```mermaid
flowchart TB
  user["Browser / k6 / Chaos Driver"]
  cf["Cloudflare Edge (WAF + Access + Tunnel)"]
  trf["Traefik Ingress (ClusterIP + RateLimit)"]

  subgraph ns_euroclear["Namespace: euroclear (PSA restricted)"]
    console["console (Next.js 16 BFF + UI :3000)"]
    api["payments-api (Go 1.27 :8080)"]
    worker["payments-worker (Go 1.27 Temporal Worker :8080)"]
    vop["vop-service (Rust 1.100 axum :8081)"]
    banksim["bank-simulator (Go 1.27 ISO 20022 PSP :8080)"]
    fraud["fraud-detector (Go 1.27 Redpanda Consumer :8080)"]
    recon["reconciliation (Go 1.27 24/7 Engine :8080)"]
    sanc["sanctions-screener (Rust CronJob)"]
  end

  subgraph ns_data["Namespace: data"]
    pg["PostgreSQL (CNPG: ledger + temporal DBs :5432)"]
    redis["Redis (Sanctions Dir + Fraud Lua Windows :6379)"]
    temporal["Temporal Server (Workflows + Timers :7233)"]
    dbz["Debezium Server (WAL Outbox CDC)"]
    rp["Redpanda (payments.events.v1, fraud.alerts.v1 :9092)"]
  end

  subgraph ns_obs["Namespace: observability"]
    otel["OTel Collector (OTLP 4317/4318 + Prom Scrape)"]
    lgtm["Grafana LGTM (Prometheus + Tempo + Loki + Dashboards)"]
  end

  user -->|"HTTPS / SSE"| cf --> trf --> console
  console -->|"BFF REST + traceparent"| api
  console -->|"BFF Fault Control"| banksim
  console -->|"BFF Recon API"| recon

  api -->|"VoP HTTP (fail-open NOAP)"| vop
  api -->|"Sanctions lookup <1ms (fail-closed)"| redis
  api -->|"ACID Hold + Outbox + Idempotency"| pg
  api -->|"Start SCTInstPayment"| temporal

  worker -->|"Poll tasks"| temporal
  worker -->|"pacs.008 / pacs.028 / pacs.004"| banksim
  worker -->|"Settle / Revert / MarkUncertain"| pg

  pg -->|"Logical WAL (dbz_outbox_slot)"| dbz
  dbz -->|"Outbox Event Router"| rp
  rp -->|"Consume payments.events.v1"| fraud
  fraud -->|"Atomic 2-state Lua window"| redis
  fraud -->|"Persist alerts"| pg
  fraud -->|"Publish fraud.alerts.v1"| rp

  recon -->|"REPEATABLE READ invariants"| pg
  recon -->|"GET /iso20022/camt053"| banksim

  sanc -->|"Read customer IBANs + audit"| pg
  sanc -->|"Publish sanc:sha256(iban)"| redis

  api -.->|"OTLP/HTTP"| otel
  worker -.->|"OTLP/HTTP"| otel
  vop -.->|"OTLP/HTTP + /metrics"| otel
  banksim -.->|"OTLP/HTTP"| otel
  console -.->|"OTLP/HTTP"| otel
  fraud -.->|"OTLP/HTTP"| otel
  recon -.->|"OTLP/HTTP"| otel
  otel --> lgtm
```

---

## C4 Level 3 — Core Components (`payments-api`, `payments-worker`, `vop-service`)

```mermaid
flowchart LR
  subgraph payments_api["payments-api (Go)"]
    router["chi Router + OTel RED Middleware + Recoverer"]
    vop_cli["vopclient (Fail-open NOAP + traceparent)"]
    sanc_chk["sanctions.Directory (Redis <1ms fail-closed)"]
    idem["idempotency.Store (SHA-256 request hash + 409 lock)"]
    pay_svc["payments.Service (ISO 20022 validation + ACID tx)"]
    ledger_st["ledger.Store (Ascending UUID locks + Zero-sum tx)"]
    wf_start["workflow.Starter (sctinst:sha256 + REJECT_DUPLICATE)"]
  end

  subgraph vop_svc["vop-service (Rust)"]
    axum_h["Axum Handler + W3C traceparent + Bounded OTLP Queue"]
    cb["PspCircuitRegistry (Per-PSP Closed/Open/HalfOpen)"]
    core["vop-core (NFKD + Legal Forms + JW/OSA/Phonetic + vop-rules.toml)"]
    dir["PayeeDirectory (Simulated European PSPs)"]
  end

  subgraph payments_worker["payments-worker (Go)"]
    wf["SCTInstPayment Workflow (10s Timer + Selector + pacs.028 Loop)"]
    acts["Activities (SendPacs008 MaxAttempts=1, InquirePacs028, SendPacs004Return, Settle/Revert/MarkUncertain)"]
    bank_cli["bankclient (No redirects, no blind retries, ISO 20022 XML)"]
  end

  router --> vop_cli --> axum_h
  axum_h --> cb --> dir
  axum_h --> core

  router --> pay_svc
  pay_svc --> sanc_chk
  pay_svc --> idem
  pay_svc --> ledger_st
  router --> wf_start --> wf
  wf --> acts
  acts --> bank_cli
  acts --> pay_svc
```

---

## Sequence 1 — Happy-Path SEPA Instant Transfer (VoP + ACID Hold + Temporal + Outbox CDC + Fraud)

```mermaid
sequenceDiagram
  autonumber
  actor Payer as Console / Client
  participant API as payments-api
  participant VoP as vop-service (Rust)
  participant Redis as Redis
  participant PG as PostgreSQL (Ledger + Outbox)
  participant Temp as Temporal + payments-worker
  participant Bank as bank-simulator (Receiving PSP)
  participant CDC as Debezium + Redpanda + fraud-detector

  Payer->>API: POST /v1/vop (iban, party_name, party_type)
  API->>VoP: POST /v1/vop/verify (traceparent)
  VoP-->>API: 200 OK (MTCH / CMTC + suggested_name / NMTC / NOAP)
  API-->>Payer: 200 OK (VoP verdict + rules_version)

  Payer->>API: POST /v1/payments (Idempotency-Key, EndToEndId, amount_minor)
  API->>Redis: GET sanc:sha256(debtor/creditor IBAN)
  Redis-->>API: clear (<1 ms)
  API->>PG: idem.Claim (separate TX); then BEGIN TX: CreateHoldTx + INSERT payment + INSERT outbox(FundsReserved) + idempotency.CompleteTx + COMMIT
  PG-->>API: COMMIT OK (payment_id, status=reserved, hold=active)
  API->>Temp: StartWorkflow SCTInstPayment (id=sctinst:sha256, REJECT_DUPLICATE)
  API-->>Payer: 201 Created (payment JSON)

  Temp->>Bank: SendPacs008 (MaxAttempts=1, ScheduleToClose=9s, pacs.008 XML)
  Bank-->>Temp: 200 OK (pacs.002 ACCP)
  Temp->>PG: BEGIN TX: SettleHoldTx (debtor held -> settlement available) + status=settled + outbox(PaymentSettled) + COMMIT
  PG-->>Temp: Settled

  PG-->>CDC: WAL logical slot (dbz_outbox_slot) -> payments.events.v1
  CDC->>Redis: Atomic 2-state Lua velocity/high-value window (event_id dedup)
  CDC->>PG: Persist fraud_alerts (if threshold triggered)
```

---

## Sequence 2 — 12-Second Receiving-Bank Hang & Uncertain-Outcome Protocol (ADR-0004)

```mermaid
sequenceDiagram
  autonumber
  participant Temp as SCTInstPayment (Temporal)
  participant Worker as payments-worker Activities
  participant Bank as bank-simulator (mode=timeout_12s)
  participant PG as PostgreSQL (Ledger + Outbox)

  Note over Temp: Start durable 10 s SLA deadline timer before dispatch
  Temp->>Worker: SendPacs008 (MaxAttempts=1, ScheduleToCloseTimeout=9s)
  Worker->>Bank: POST /iso20022/pacs008
  Note over Bank: Hangs 12 s (> 10 s EPC SLA)
  Worker--xTemp: 9 s Activity Timeout (never blindly retried!)

  Temp->>PG: MarkUncertain (status=uncertain, hold stays ACTIVE, outbox=PaymentUncertain)
  Note over Temp: Never fall back to regular SCT; start exponential pacs.028 inquiry loop

  loop Exponential backoff (500 ms .. 4 s, max 5 attempts)
    Temp->>Worker: InquirePacs028 (uetr)
    Worker->>Bank: POST /iso20022/pacs028
    alt Receiving PSP confirms not booked (RJCT / NOOR)
      Bank-->>Worker: pacs.002 RJCT (NOOR)
      Worker-->>Temp: StatusRJCT
      Temp->>PG: RevertPayment (ReleaseHoldTx -> debtor available, status=reverted)
    else Receiving PSP committed late (ACCP after 10 s SLA)
      Bank-->>Worker: pacs.002 ACCP (late commit)
      Worker-->>Temp: StatusACCP (isLate == true)
      Temp->>PG: SettlePayment (exact-once clearing consistency)
      Temp->>Worker: SendPacs004Return (ReasonCode=TM01)
      Worker->>Bank: POST /iso20022/pacs004 (return request)
    else Inquiry attempts exhausted without finality
      Note over Temp,PG: Keep status=uncertain & hold=active for 24/7 reconciliation triage
    end
  end
```

---

## Sequence 3 — Double-Entry Accounting Lifecycle (`account_heads` + Deferred Zero-Sum Triggers)

```mermaid
sequenceDiagram
  autonumber
  participant Caller as Service / Activity
  participant PG as PostgreSQL (Ledger Schema)

  Note over Caller,PG: Phase A — Reserve Hold (POST /v1/payments -> CreateHoldTx)
  Caller->>PG: SELECT account_heads (debtor); UPDATE account_heads (available -= amount, held += amount, WHERE last_seq = $5)
  Caller->>PG: INSERT journal + 2 postings (-amount available, +amount held)
  Caller->>PG: INSERT holds (status=active) + INSERT payment + INSERT outbox(FundsReserved) + idempotency.CompleteTx
  PG->>PG: COMMIT -> Deferred triggers verify SUM(postings) == 0 & available >= 0

  alt Settlement (ACCP)
    Note over Caller,PG: Phase B1 — Settle Hold (SettleHoldTx)
    Caller->>PG: SELECT holds FOR UPDATE; UPDATE account_heads in ASC UUID order (debtor, settlement; optimistic last_seq)
    Caller->>PG: INSERT journal + 2 postings (-amount debtor/held, +amount settlement/available)
    Caller->>PG: UPDATE holds (status=settled) + UPDATE payments (status=settled) + INSERT outbox(PaymentSettled)
    PG->>PG: COMMIT -> Deferred triggers verify zero-sum
  else Reversion (RJCT / Timeout-Partition)
    Note over Caller,PG: Phase B2 — Release Hold (ReleaseHoldTx)
    Caller->>PG: SELECT holds FOR UPDATE; UPDATE account_heads (debtor: held -= amount, available += amount; optimistic last_seq)
    Caller->>PG: INSERT journal + 2 postings (-amount debtor/held, +amount debtor/available)
    Caller->>PG: UPDATE holds (status=released) + UPDATE payments (status=reverted) + INSERT outbox(PaymentReverted)
    PG->>PG: COMMIT -> Deferred triggers verify zero-sum
  end
```
