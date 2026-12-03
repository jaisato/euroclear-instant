# ISO 20022 & SEPA Instant (SCT Inst) Glossary

Reference mapping between **Regulation (EU) 2024/886** (Instant Payments Regulation), the **EPC 2025 SCT Inst Rulebook**, **EPC Verification of Payee (VoP) v1.1 / EPC288-23 v2.0**, and the exact contracts and packages inside EuroClear Instant.

---

## ISO 20022 Message Types

| Message | Name | Role in EuroClear Instant | Contract / Implementation |
|---|---|---|---|
| **`pacs.008.001.08`** | FI-to-FI Customer Credit Transfer | Single-transaction SEPA Instant payment instruction (`CdtTrfTxInf` length = 1, `EUR`, `<= €100,000.00`) dispatched by `payments-worker` (`SendPacs008`, `MaximumAttempts = 1`) to `bank-simulator`. | [pacs.008.001.08.xsd](../../contracts/iso20022/xsd/pacs.008.001.08.xsd) · `services/payments/internal/iso20022/` |
| **`pacs.002.001.10`** | FI-to-FI Payment Status Report | Synchronous or asynchronous status report returned by the receiving PSP (`ACCP` accepted/settled, `RJCT` rejected with EPC reason code). Also returned in response to `pacs.028` inquiries. | [pacs.002.001.10.xsd](../../contracts/iso20022/xsd/pacs.002.001.10.xsd) · `services/payments/internal/banksim/` |
| **`pacs.004.001.09`** | Payment Return | Scheme return request issued by `SCTInstPayment` (`SendPacs004Return`, `ReasonCode: TM01`) when a late `ACCP` arrives after the 10-second deadline, keeping clearing books aligned while recovering funds. | [pacs.004.001.09.xsd](../../contracts/iso20022/xsd/pacs.004.001.09.xsd) · `services/payments/internal/workflow/` |
| **`pacs.028.001.03`** | FI-to-FI Payment Status Request | Status inquiry polled with exponential backoff by `SCTInstPayment` (`InquirePacs028`) when a transfer enters `uncertain` after a network partition or dispatch timeout — replacing blind `pacs.008` retries. | [pacs.028.001.03.xsd](../../contracts/iso20022/xsd/pacs.028.001.03.xsd) · `services/payments/internal/workflow/` |
| **`camt.056.001.08`** | FI-to-FI Payment Cancellation Request | Recall / cancellation request message validated against XSD for post-settlement dispute/fraud workflows. | [camt.056.001.08.xsd](../../contracts/iso20022/xsd/camt.056.001.08.xsd) · `services/payments/internal/iso20022/` |
| **`camt.053`** (JSON statement) | Bank-to-Customer / Clearing Statement | Authoritative receiving-PSP statement exposed by `bank-simulator` (`GET /iso20022/camt053`) and compared by `reconciliation` against the local PostgreSQL ledger to detect 6 break classes. | [banksim-api.yaml](../../contracts/openapi/banksim-api.yaml) · `services/payments/internal/recon/` |

---

## Core Identifiers & Validation Rules

| Term | Format & Rule | Purpose in EuroClear Instant |
|---|---|---|
| **UETR** | UUID v4 (RFC 4122 lowercase 36-char string) | Globally unique End-to-End Transaction Reference generated per payment (`payments.uetr UNIQUE`), used by `bank-simulator` for duplicate coalescing, `pacs.028` inquiries, and `camt.053` reconciliation. |
| **EndToEndId** | 1..35 characters, restricted ISO 20022 charset (`[A-Za-z0-9/?:().,'+- ]`, no leading/trailing `/`, no `//`, no `_`) | Payer-assigned payment reference unique per debtor account (`UNIQUE (debtor_account_id, end_to_end_id)`), hashed with `debtorBIC` and `debtorAccountID` into the deterministic Temporal `WorkflowID` (`sctinst:<sha256>`). |
| **Idempotency-Key** | Client HTTP header on `POST /v1/payments` | Prevents duplicate execution across client/network retries: identical SHA-256 request body replays `201 Created` + `Idempotent-Replay: true`; concurrent in-flight race returns `409 idempotency_in_progress`; mismatched payload returns `422`. |
| **IBAN** | ISO 13616 (country-specific length + ISO 7064 Mod-97 checksum `== 1`, check digits `02..98`) | Normalized uppercase without whitespace in both Go (`iso20022.ValidateIBAN`) and Rust (`directory::normalize_and_validate_iban`). |
| **BIC (BICFI)** | ISO 9362 (8 or 11 uppercase alphanumeric chars; chars 5–6 country code, cross-checked against IBAN country code by `vop-service`) | Identifies debtor/creditor PSPs; drives `bank-simulator` `by_bic` fault policies and `vop-service` per-PSP circuit breakers. |
| **Minor Units (`amount_minor`)** | Signed/positive 64-bit integer (`BIGINT`) in EUR cents (`€10.50 = 1050`) | Eliminates IEEE-754 floating-point rounding across PostgreSQL, Go, and TypeScript (`€0.01` to `€100,000.00` SCT Inst limit). |

---

## EPC Verification of Payee (VoP) Outcome Codes

| Code | Meaning | `suggested_name` Returned? | `requires_acknowledgement` | Console / API Behavior |
|---|---|---|---|---|
| **`MTCH`** | Exact / normalized Match (`score >= 0.95`, all tokens pass floor) | No | `false` | Green badge; payer may authorize immediately. |
| **`CMTC`** | Close Match (typo, transposition, initial, phonetic variant, omitted surname; `score >= 0.78` natural / `>= 0.76` legal) | **Yes** (actual registered holder name) | `true` | Amber warning with one-click button to adopt `suggested_name` or explicitly acknowledge warning. |
| **`NMTC`** | No Match (or `party_type` mismatch) | **No** (anti-enumeration) | `true` | Red warning (`score` withheld to block hill-climbing); payer must explicitly acknowledge APP fraud liability before paying. |
| **`NOAP`** | Verification Not Possible (`ACCOUNT_NOT_FOUND`, `ACCOUNT_CLOSED`, `vop-service` degraded `PSP_TIMEOUT` / `PSP_UNAVAILABLE` / `CIRCUIT_OPEN`, or `payments-api` `vopclient` fallback `VOP_SERVICE_TIMEOUT` / `VOP_SERVICE_UNAVAILABLE` / `VOP_SERVICE_INVALID_RESPONSE`) | **No** | `true` | Degraded/unavailable notice; never deadlocks checkout, requires explicit payer acknowledgement ([ADR-0004](../adr/0004-uncertain-outcome-protocol-vop-degradation.md)). |

---

## Status & Reason Codes Used Across Services

| Code | Domain | Meaning |
|---|---|---|
| **`ACCP`** | ISO 20022 `pacs.002` | Accepted Customer Profile — receiving PSP accepted/credited the transfer. |
| **`RJCT`** | ISO 20022 `pacs.002` | Rejected — transfer not credited; originator safely reverts the hold. |
| **`AM04`** | ISO 20022 Reason | Insufficient funds (used in `bank-simulator` `reject` fault scenarios). |
| **`NOOR`** | ISO 20022 Reason | No Original Transaction Received — returned by `bank-simulator` on `pacs.028` when a partitioned `pacs.008` was never received. |
| **`TM01`** | ISO 20022 / Workflow | Cut-off / timeout inquiry triggered when the 10-second SCT Inst SLA deadline elapses. |
| **`LATE_ACCP`** | Workflow (`internal/workflow`) | Receiving PSP confirmed `ACCP` after the 10 s deadline -> settle once + dispatch `pacs.004` return. |
| **`reserved` / `settled` / `reverted` / `uncertain`** | Ledger (`payments.status`) | Monotonic payment lifecycle states mirrored to `holds.status` (`active` / `settled` / `released`) inside ACID transactions. |
