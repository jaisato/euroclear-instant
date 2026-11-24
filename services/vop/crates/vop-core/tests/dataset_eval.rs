//! Evaluates the VoP matching engine against the 1,000-pair Spanish & European
//! labelled dataset (`tests/vop-dataset/pairs.csv`), enforcing:
//! - 0 % false `MTCH` on `NMTC` / fraud pairs
//! - <= 2 % false `NMTC` on `MTCH` / `CMTC` pairs
//! - p99 single-check latency < 5 ms (5,000 us)

use std::{path::PathBuf, time::Instant};
use vop_core::{AccountHolderRecord, MatchOutcome, MatchingRules, PartyType, match_payee};

#[test]
fn dataset_1000_pairs_meets_accuracy_and_latency_targets() {
    let manifest_dir = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    let csv_path = manifest_dir.join("../../../../tests/vop-dataset/pairs.csv");
    let raw = std::fs::read_to_string(&csv_path)
        .unwrap_or_else(|e| panic!("failed to read {}: {e}", csv_path.display()));

    let rules = MatchingRules::embedded_default();
    let mut rows = raw.lines();
    let header = rows.next().expect("csv header");
    assert_eq!(
        header,
        "id,category,party_type,query_name,holder_name,trading_names,expected"
    );

    let mut total = 0usize;
    let mut positive_total = 0usize;
    let mut negative_total = 0usize;
    let mut false_match = 0usize;
    let mut false_close = 0usize;
    let mut false_no_match = 0usize;
    let mut exact_agreement = 0usize;
    let mut latencies_ns = Vec::with_capacity(1000);

    for line in rows {
        if line.trim().is_empty() {
            continue;
        }
        let cols: Vec<&str> = line.split(',').collect();
        assert_eq!(cols.len(), 7, "bad csv row: {line}");

        let party_type = match cols[2] {
            "natural_person" => PartyType::NaturalPerson,
            "legal_entity" => PartyType::LegalEntity,
            other => panic!("unknown party_type {other} in row {line}"),
        };
        let trading_names: Vec<String> = cols[5]
            .split('|')
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .collect();
        let expected: MatchOutcome = cols[6].parse().expect("valid expected outcome");

        let record = AccountHolderRecord {
            legal_name: cols[4].to_owned(),
            party_type,
            trading_names,
        };

        let start = Instant::now();
        let res = match_payee(cols[3], &record, &rules);
        latencies_ns.push(start.elapsed().as_nanos());

        // Privacy invariant: NMTC must never leak suggested_name; CMTC always provides it.
        match res.outcome {
            MatchOutcome::CloseMatch => {
                assert_eq!(
                    res.suggested_name.as_deref(),
                    Some(record.legal_name.as_str())
                );
            }
            MatchOutcome::Match | MatchOutcome::NoMatch | MatchOutcome::NotPossible => {
                assert_eq!(res.suggested_name, None);
            }
        }

        total += 1;
        if res.outcome == expected {
            exact_agreement += 1;
        }
        if expected == MatchOutcome::NoMatch {
            negative_total += 1;
            if res.outcome == MatchOutcome::Match {
                false_match += 1;
                eprintln!(
                    "FALSE MTCH row {}: query={:?} holder={:?} score={:.3}",
                    cols[0], cols[3], cols[4], res.score
                );
            } else if res.outcome == MatchOutcome::CloseMatch {
                false_close += 1;
                eprintln!(
                    "FALSE CMTC (leak!) row {}: query={:?} holder={:?} score={:.3}",
                    cols[0], cols[3], cols[4], res.score
                );
            }
        } else {
            positive_total += 1;
            if res.outcome == MatchOutcome::NoMatch {
                false_no_match += 1;
                eprintln!(
                    "FALSE NMTC row {}: query={:?} holder={:?} expected={} score={:.3}",
                    cols[0], cols[3], cols[4], expected, res.score
                );
            }
        }
    }

    assert_eq!(
        total, 1000,
        "dataset must contain exactly 1,000 labelled pairs"
    );

    latencies_ns.sort_unstable();
    let p50_us = latencies_ns[total / 2] as f64 / 1_000.0;
    let p99_us = latencies_ns[(total * 99) / 100] as f64 / 1_000.0;
    let false_nmtc_pct = (false_no_match as f64 / positive_total as f64) * 100.0;
    let false_mtch_pct = (false_match as f64 / negative_total as f64) * 100.0;

    eprintln!(
        "VoP 1,000-pair eval: exact={exact_agreement}/{total} false_MTCH={false_match}/{negative_total} ({false_mtch_pct:.2}%) false_CMTC={false_close}/{negative_total} false_NMTC={false_no_match}/{positive_total} ({false_nmtc_pct:.2}%) p50={p50_us:.1}us p99={p99_us:.1}us"
    );

    assert_eq!(
        false_match, 0,
        "fraud safety violated: false MTCH must be 0"
    );
    assert_eq!(
        false_close, 0,
        "anti-enumeration violated: false CMTC on NMTC rows must be 0"
    );
    assert!(
        false_nmtc_pct <= 2.0,
        "false NMTC rate {false_nmtc_pct:.2}% exceeds 2.0% threshold"
    );
    assert!(
        p99_us < 5_000.0,
        "p99 latency {p99_us:.1}us exceeds 5 ms (5000 us) target"
    );
}
