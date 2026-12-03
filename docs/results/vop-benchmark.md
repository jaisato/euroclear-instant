# Verification of Payee (VoP) Accuracy & Latency Benchmark Report

Measured locally via `make vop-bench` (`services/vop/crates/vop-core`) against the 1,000-pair labelled Spanish and European dataset ([pairs.csv](../../tests/vop-dataset/pairs.csv)) using ruleset `vop-rules.toml` (`version = "2.0.0-sim"`, EPC288-23 v2.0 inspired; see [ADR-0005](../adr/0005-parameterised-versioned-vop-rules.md)).

## Reproducibility

```bash
# Run both the 1,000-pair accuracy/latency evaluation and Criterion micro-benchmarks
make vop-bench

# Equivalent underlying commands (via containerized Rust in scripts/cargo.sh if no local rustc)
./scripts/cargo.sh test -p vop-core --test dataset_eval -- --nocapture
./scripts/cargo.sh bench -p vop-core --bench vop_bench -- --quick
```

---

## 1. 1,000-Pair Accuracy & Privacy Evaluation (`dataset_eval.rs`)

### Dataset Composition (`tests/vop-dataset/pairs.csv`)

1,000 labelled pairs (`600` natural persons, `400` legal entities):

| Expected Outcome | Total Pairs | Categories Covered |
|---|---:|---|
| **`MTCH`** (Match) | **250** | `person_exact_norm` (100), `eu_person_norm` (50), `legal_exact_or_trade` (100) |
| **`CMTC`** (Close Match) | **350** | `person_initial` (50), `person_omitted_surname` (50), `person_transposition_typo` (50), `person_phonetic` (50), `legal_form_conflict` (75), `legal_typo` (75) |
| **`NMTC`** (No Match / Fraud Spoof) | **400** | `fraud_diff_firstname` (120), `unrelated_person` (100), `fraud_company_spoof` (100), `unrelated_company` (50), `fraud_initial_only` (15), `non_latin_script` (15) |

### Measured Results (`cargo test -p vop-core --test dataset_eval -- --nocapture`)

```text
VoP 1,000-pair eval: exact=906/1000 false_MTCH=0/400 (0.00%) false_CMTC=0/400 false_NMTC=0/600 (0.00%) p50=47.1us p99=122.0us
test dataset_1000_pairs_meets_accuracy_and_latency_targets ... ok
```

| Metric | Measured Value | Hard CI Gate | Result |
|---|---:|---:|---|
| **False `MTCH` on `NMTC` / fraud pairs** | **0 / 400 (0.00%)** | `0%` | **PASS** |
| **False `CMTC` on `NMTC` / fraud pairs (anti-enumeration)** | **0 / 400 (0.00%)** | `0%` | **PASS** |
| **False `NMTC` on legitimate `MTCH`/`CMTC` pairs** | **0 / 600 (0.00%)** | `<= 2.0%` | **PASS** |
| **Exact 3-way label agreement (`MTCH` / `CMTC` / `NMTC`)** | **906 / 1,000 (90.6%)** | Informational* | **PASS** |
| **Privacy invariant (`suggested_name` only on `CMTC`)** | **1,000 / 1,000 (100%)** | `100%` | **PASS** |
| **Single-check latency (unoptimized `debug` profile)** | **p50 = 47.1 µs · p99 = 122.0 µs** | `p99 < 5,000 µs (5 ms)` | **PASS** |

*\*The remaining 94 rows sit strictly on the conservative `MTCH` <-> `CMTC` boundary (e.g., triggering a close-match confirmation prompt with `suggested_name`), with **0** fraud bypasses and **0** false rejections.*

---

## 2. Criterion Optimized Micro-Benchmarks (`vop_bench.rs`)

Executed under Cargo's optimized `bench` (release) profile (`--quick`):

```text
vop_natural_person_close_match
                        time:   [1.0098 µs 1.0152 µs 1.0165 µs]

vop_legal_entity_trading_name
                        time:   [2.5240 µs 2.5996 µs 2.6185 µs]
```

| Benchmark | Input -> Registered Holder | Mean Latency (95% CI) | Single-Core Throughput |
|---|---|---:|---:|
| **`vop_natural_person_close_match`** | `"Jose Maria Nunez Cruz"` -> `"José María Núñez de la Cruz"` (natural person) | **1.0152 µs** (`1.0098 – 1.0165 µs`) | ~985,000 checks/s |
| **`vop_legal_entity_trading_name`** | `"Inditex SA"` -> `"Industria de Diseño Textil, S.A."` (trading names: `Inditex`, `Zara`) | **2.5996 µs** (`2.5240 – 2.6185 µs`) | ~385,000 checks/s |

## 3. End-to-End HTTP Latency Context

When called over HTTP across the `payments-api -> vop-service` network boundary under sustained load (see [load-baseline.md](load-baseline.md)):

- **20 TPS smoke (`SMOKE=1`):** `p50 = 0.82 ms`, `p95 = 1.17 ms`, `p99 = 1.70 ms`
- **100 TPS stress (`TPS=100 DURATION=30s`):** `p50 = 0.80 ms`, `p95 = 1.35 ms`, `p99 = 2.25 ms` (well below the `< 5 ms` p99 VoP SLO target)
