//! Sanctions screening engine reusing `vop-core` normalisation and matching.
//!
//! Screens customer accounts symmetrically against every alias in the EU
//! Consolidated Financial Sanctions list:
//! - When `account.party_type` is `None` (no authoritative party-type column in
//!   the ledger), screens against **all** sanction entries using each entry's
//!   `party_type` so legal entities without European legal-form suffixes or
//!   individuals appending fake suffixes can never evade screening.
//! - Evaluates `vop_core::match_payee` in **both** directions
//!   `(account_name -> alias)` and `(alias -> account_name)` so accounts with
//!   extra middle names, second surnames, or subsidiary words relative to a
//!   shorter sanctioned alias are never silently cleared.
//! - Maps outcomes to compliance decisions:
//!   - `MTCH` -> [`SanctionsDecision::Blocked`]
//!   - `CMTC` -> [`SanctionsDecision::Review`]
//!   - `NMTC` -> [`SanctionsDecision::Clear`]

use crate::{feed::sha256_hex, parser::SanctionEntry};
use serde::{Deserialize, Serialize};
use uuid::Uuid;
use vop_core::{AccountHolderRecord, MatchOutcome, MatchingRules, PartyType, match_payee};

/// Redis key prefix shared with Go `payments-api` (`sanc:{sha256(iban)}`).
pub const REDIS_KEY_PREFIX: &str = "sanc:";

/// Compliance screening decision written to Redis and `sanctions_audit`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(rename_all = "UPPERCASE")]
pub enum SanctionsDecision {
    /// No match against the EU sanctions list.
    Clear,
    /// Close match requiring compliance review (does not auto-block instant rail).
    Review,
    /// High-confidence match: payment initiation is blocked (HTTP 403).
    Blocked,
}

impl SanctionsDecision {
    /// Lowercase PostgreSQL `sanctions_decision` enum literal.
    #[must_use]
    pub const fn pg_enum(self) -> &'static str {
        match self {
            Self::Clear => "clear",
            Self::Review => "review",
            Self::Blocked => "blocked",
        }
    }
}

/// Customer account loaded from the ledger portfolio for batch screening.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CustomerAccount {
    /// Account UUID (`accounts.id`).
    pub id: Uuid,
    /// Canonical or raw IBAN (`accounts.iban`).
    pub iban: String,
    /// Account holder legal name (`accounts.holder_name`).
    pub holder_name: String,
    /// Authoritative party type when known; `None` screens against all
    /// sanction entries regardless of person/enterprise classification.
    pub party_type: Option<PartyType>,
}

/// Result of screening a single [`CustomerAccount`] against the EU sanctions list.
#[derive(Debug, Clone, PartialEq)]
pub struct ScreeningOutcome {
    /// Account UUID.
    pub account_id: Uuid,
    /// Lowercase hex SHA-256 of canonical IBAN (never stores raw IBAN in Redis keys).
    pub iban_hash: String,
    /// Final highest-severity decision across all sanction entries and aliases.
    pub decision: SanctionsDecision,
    /// Matched EU reference number (empty when `Clear`).
    pub matched_entry_id: String,
    /// Matched sanction alias name (empty when `Clear`).
    pub matched_name: String,
    /// Highest match score in `0.0..=1.0` (`0.0` when `Clear`).
    pub score: f64,
}

/// JSON value stored in Redis under `sanc:{iban_hash}` for `<1 ms` lookup by
/// `payments-api`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DirectoryRecord {
    /// Compliance decision (`CLEAR`, `REVIEW`, `BLOCKED`).
    pub decision: SanctionsDecision,
    /// Screening run UUID that produced this entry.
    pub run_id: Uuid,
    /// Matched EU reference number (omitted when `CLEAR`).
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub matched_entry_id: String,
    /// Unix epoch seconds when screened.
    pub screened_at_unix: u64,
}

/// Canonicalises an IBAN (strips whitespace, ASCII uppercase) and returns its
/// lowercase 64-character hex SHA-256 digest.
///
/// Must stay bit-for-bit identical to Go `sanctions.HashIBAN`.
#[must_use]
pub fn hash_iban(raw_iban: &str) -> String {
    let canonical: String = raw_iban
        .chars()
        .filter(|c| !c.is_whitespace())
        .map(|c| c.to_ascii_uppercase())
        .collect();
    sha256_hex(canonical.as_bytes())
}

/// Formats the Redis directory key (`sanc:{iban_hash}`).
#[must_use]
pub fn redis_key(iban_hash: &str) -> String {
    format!("{REDIS_KEY_PREFIX}{iban_hash}")
}

/// Screens `account` symmetrically against all applicable `entries` using
/// `vop-core` matching rules.
///
/// Returns the highest severity hit (`Blocked` > `Review` > `Clear`), breaking
/// ties by score.
#[must_use]
pub fn screen_account(
    account: &CustomerAccount,
    entries: &[SanctionEntry],
    rules: &MatchingRules,
) -> ScreeningOutcome {
    let hashed = hash_iban(&account.iban);
    let mut best_decision = SanctionsDecision::Clear;
    let mut best_score = 0.0_f64;
    let mut best_entry_id = String::new();
    let mut best_name = String::new();

    for entry in entries {
        if let Some(known_type) = account.party_type
            && entry.party_type != known_type
        {
            continue;
        }
        for alias in &entry.names {
            let (decision, score) =
                evaluate_symmetric(&account.holder_name, alias, entry.party_type, rules);
            if decision > best_decision
                || (decision == best_decision
                    && decision != SanctionsDecision::Clear
                    && score > best_score)
            {
                best_decision = decision;
                best_score = score;
                best_entry_id.clone_from(&entry.eu_reference);
                best_name.clone_from(alias);
            }
        }
    }

    ScreeningOutcome {
        account_id: account.id,
        iban_hash: hashed,
        decision: best_decision,
        matched_entry_id: best_entry_id,
        matched_name: best_name,
        score: best_score,
    }
}

fn evaluate_symmetric(
    account_name: &str,
    alias: &str,
    party_type: PartyType,
    rules: &MatchingRules,
) -> (SanctionsDecision, f64) {
    let forward_holder = AccountHolderRecord {
        legal_name: alias.to_owned(),
        party_type,
        trading_names: Vec::new(),
    };
    let forward = match_payee(account_name, &forward_holder, rules);

    let reverse_holder = AccountHolderRecord {
        legal_name: account_name.to_owned(),
        party_type,
        trading_names: Vec::new(),
    };
    let reverse = match_payee(alias, &reverse_holder, rules);

    let f_dec = outcome_to_decision(forward.outcome);
    let r_dec = outcome_to_decision(reverse.outcome);

    if r_dec > f_dec || (r_dec == f_dec && reverse.score > forward.score) {
        (r_dec, reverse.score)
    } else {
        (f_dec, forward.score)
    }
}

const fn outcome_to_decision(outcome: MatchOutcome) -> SanctionsDecision {
    match outcome {
        MatchOutcome::Match => SanctionsDecision::Blocked,
        MatchOutcome::CloseMatch => SanctionsDecision::Review,
        MatchOutcome::NoMatch | MatchOutcome::NotPossible => SanctionsDecision::Clear,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::parser::{SAMPLE_EU_SANCTIONS_XML, parse_eu_sanctions_xml};

    #[test]
    fn hash_iban_matches_cross_language_golden_vector() {
        // Golden vector verified against Go `sanctions.HashIBAN("ES7921000813610123456789")`.
        let h1 = hash_iban("es79\t2100 0813\u{00A0}6101 2345 6789");
        let h2 = hash_iban("ES7921000813610123456789");
        assert_eq!(h1, h2);
        assert_eq!(
            h1,
            "f06ea11a3fe02a4e522fc42873c149fa9c76dc5a41e4ee98a0fb702266cccb7a"
        );
        assert_eq!(
            redis_key(&h1),
            "sanc:f06ea11a3fe02a4e522fc42873c149fa9c76dc5a41e4ee98a0fb702266cccb7a"
        );
    }

    #[test]
    fn screens_exact_diacritic_alias_enterprise_evasion_and_symmetric_superset_cases() {
        let list = parse_eu_sanctions_xml(SAMPLE_EU_SANCTIONS_XML).expect("fixture");
        let rules = MatchingRules::embedded_default();

        // Exact match with diacritic/ligature folding.
        let blocked_person = screen_account(
            &CustomerAccount {
                id: Uuid::new_v4(),
                iban: "DE89370400440532013000".into(),
                holder_name: "Hans-Juergen Weiss".into(),
                party_type: Some(PartyType::NaturalPerson),
            },
            &list.entries,
            &rules,
        );
        assert_eq!(blocked_person.decision, SanctionsDecision::Blocked);
        assert_eq!(blocked_person.matched_entry_id, "EU.9003.42");
        assert_eq!(blocked_person.decision.pg_enum(), "blocked");

        // Evasion test 1: enterprise WITHOUT legal-form suffix ("Meridian Maritime")
        // when party_type is None must still be caught as BLOCKED.
        let no_suffix_corp = screen_account(
            &CustomerAccount {
                id: Uuid::new_v4(),
                iban: "ES9121000418450200051332".into(),
                holder_name: "Meridian Maritime".into(),
                party_type: None,
            },
            &list.entries,
            &rules,
        );
        assert_eq!(no_suffix_corp.decision, SanctionsDecision::Blocked);
        assert_eq!(no_suffix_corp.matched_entry_id, "EU.9004.77");

        // Evasion test 2: sanctioned person with extra middle name ("Hans-Jürgen Karl Weiß")
        // vs shorter sanctioned alias ("Hans-Jürgen Weiß") caught symmetrically as REVIEW.
        let extra_middle = screen_account(
            &CustomerAccount {
                id: Uuid::new_v4(),
                iban: "DE89370400440532013000".into(),
                holder_name: "Hans-Jürgen Karl Weiß".into(),
                party_type: None,
            },
            &list.entries,
            &rules,
        );
        assert_eq!(extra_middle.decision, SanctionsDecision::Review);
        assert_eq!(extra_middle.matched_entry_id, "EU.9003.42");

        // Evasion test 3: sanctioned enterprise with extra subsidiary word
        // ("Meridian Maritime International S.A.") caught symmetrically as REVIEW.
        let extra_sub = screen_account(
            &CustomerAccount {
                id: Uuid::new_v4(),
                iban: "ES9121000418450200051332".into(),
                holder_name: "Meridian Maritime International S.A.".into(),
                party_type: None,
            },
            &list.entries,
            &rules,
        );
        assert_eq!(extra_sub.decision, SanctionsDecision::Review);
        assert_eq!(extra_sub.matched_entry_id, "EU.9004.77");

        // Close match (omitted second surname) triggers REVIEW.
        let review_person = screen_account(
            &CustomerAccount {
                id: Uuid::new_v4(),
                iban: "ES7921000813610123456789".into(),
                holder_name: "Alejandra Núñez".into(),
                party_type: None,
            },
            &list.entries,
            &rules,
        );
        assert_eq!(review_person.decision, SanctionsDecision::Review);
        assert_eq!(review_person.matched_entry_id, "EU.9002.15");
        assert_eq!(review_person.decision.pg_enum(), "review");

        // Clean customer returns CLEAR with zero score and empty matched_entry_id.
        let clean = screen_account(
            &CustomerAccount {
                id: Uuid::new_v4(),
                iban: "NL91ABNA0417164300".into(),
                holder_name: "María García López".into(),
                party_type: None,
            },
            &list.entries,
            &rules,
        );
        assert_eq!(clean.decision, SanctionsDecision::Clear);
        assert!(clean.matched_entry_id.is_empty());
        assert_eq!(clean.score, 0.0);
        assert_eq!(clean.decision.pg_enum(), "clear");
    }
}
