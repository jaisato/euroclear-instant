# ADR-0005: Parameterised and Versioned VoP Matching Rules

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** EuroClear Instant Architecture
- **Related:** [ADR-0001](0001-go-payments-rust-vop.md), [ADR-0004](0004-uncertain-outcome-protocol-vop-degradation.md)

## Context and Problem Statement

The European Payments Council (EPC) Verification of Payee (VoP) matching guidance (`EPC288-23 v2.0`, published November 2026) evolves as European PSPs calibrate the trade-off between:
- **False `NMTC` (No Match) friction:** Legitimate payers blocked by diacritics (`María García` vs `Maria Garcia`), European ligatures (`ß -> ss`, `æ -> ae`, `ø -> o`), word reordering, omitted Spanish second surnames, honorifics (`Dr.`, `Sra.`), or legal-form abbreviations (`S.L.U.`, `S.A.`, `GmbH`, `B.V.`, `S.A.S.`).
- **False `MTCH` / `CMTC` fraud (APP impersonation):** Attackers registering lookalike names (`JOSE GARCIA` vs `JUAN GARCIA`), swapping legal forms (`SL` vs `SA`), or exploiting continuous similarity scores to enumerate real account holder names (hill-climbing attacks).

Hardcoding thresholds inside Rust source code would prevent auditing which rule version produced a past VoP decision and force code edits to tune sensitivity.

## Decision Drivers

- **Auditability:** Every VoP response must include the exact `rules_version` (`2.0.0-sim`) that evaluated the match.
- **Anti-enumeration / GDPR minimization:** Never disclose the real holder name on `NMTC` or `NOAP`; only return `suggested_name` on `CMTC` and withhold continuous similarity scores on `NMTC` and party-type mismatches.
- **Deterministic regression testing:** Rule changes must be gated in CI against a labelled 1,000-pair European dataset (`tests/vop-dataset/`) including adversarial fraud attempts.
- **Separate natural-person vs legal-entity rules:** Stripping legal forms (`S.L.`, `GmbH`) is valid for legal entities, not for natural persons whose surname happens to match an abbreviation.

## Considered Options

1. **Externalized, versioned TOML rules file (`services/vop/vop-rules.toml`) embedded at compile time with optional runtime override (`VOP_RULES_PATH`), validated on load against strict mathematical invariants.**
2. **Hardcoded Rust constants inside `vop-core/src/matcher.rs`.**
3. **Database-backed dynamic rules table edited at runtime.**

## Decision Outcome

Chosen option: **Option 1 — Versioned `vop-rules.toml` (`services/vop/vop-rules.toml`) + compile-time embed + `VOP_RULES_PATH` override + 1,000-pair CI evaluation dataset**.

### Key Implementation Details (`services/vop/crates/vop-core/`)

- **Normalization pipeline (`normalize.rs`, `legal.rs`):**
  - NFKD Unicode decomposition + European ligature folding (`ß -> ss`, `æ -> ae`, `œ -> oe`, `ø -> o`, `ł -> l`, `đ -> d`).
  - Longest-first legal-form extraction (`S.L.U.`, `S.L.`, `S.A.`, `GmbH`, `B.V.`, `S.A.S.`, `S.p.A.`, `SARL`, `Ltd`) applied **only** when `party_type == legal_entity`.
  - Honorific/stopword handling conditioned on `party_type`, verified with `proptest` invariants.
- **Hybrid Scoring (`matcher.rs`, `similarity.rs`, `vop-rules.toml`):**
  - Blended score: `0.60 * token_set + 0.25 * jaro_winkler + 0.15 * damerau_levenshtein`, plus `+0.10` Spanish/European phonetic key bonus per token pair.
  - Natural persons: `match_threshold = 0.95`, `close_match_threshold = 0.78`, `min_token_score_for_match = 0.85`, `min_token_score_for_close = 0.68`, initial anchor guard (`initial_anchor_min_score = 0.85`).
  - Legal entities: `match_threshold = 0.95`, `close_match_threshold = 0.76`, conflicting legal-form penalty (`legal_form_mismatch_penalty = 0.06`), trading-name support (e.g., `Inditex` / `Zara`).
- **Privacy & Anti-Enumeration (`vop-service/src/lib.rs`):**
  - `suggested_name` is serialized **only** for `CMTC`.
  - `score` is omitted (`None`) on `NMTC`, `NOAP`, and `party_type` mismatches to block hill-climbing enumeration.
  - Party-type mismatches (`natural_person` vs `legal_entity`) immediately return `NMTC` without disclosing name or score.
- **Load-time Validation (`rules.rs`):** Rejects invalid thresholds (`close >= match`, weights not summing to `1.0`, out-of-range values) before starting the HTTP server.

### Consequences

- **Positive:** Every API response carries `rules_version` (`2.0.0-sim`) for regulatory audit; threshold tuning requires a PR validated automatically against the 1,000-pair `dataset_eval` test in CI; `vop-core` is reused verbatim by `sanctions-screener`.
- **Negative:** Changing rules in production requires updating a ConfigMap/image and restarting pods (intentional — GitOps-audited rule changes are preferred over unversioned mutable DB rows).

## Pros and Cons of Rejected Options

- **Hardcoded constants:** No clean separation between algorithm and EPC rule calibration; harder to deploy country/scheme-specific overrides via `VOP_RULES_PATH`.
- **Mutable database rules:** Introduces runtime DB dependency into the `< 5 ms` VoP hot path and risks unaudited live threshold changes bypassing the 1,000-pair regression suite.
