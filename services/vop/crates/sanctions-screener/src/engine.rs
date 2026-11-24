//! Sanctions screening engine reusing `vop-core` normalisation and matching.
//!
//! Screens customer accounts against every alias in the EU Consolidated
//! Financial Sanctions list, mapping VoP outcomes to compliance decisions:
//! - `MTCH` -> [`SanctionsDecision::Blocked`]
//! - `CMTC` -> [`SanctionsDecision::Review`]
//! - `NMTC` -> [`SanctionsDecision::Clear`]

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
    /// Party type for screening (`NaturalPerson` or `LegalEntity`).
    pub party_type: PartyType,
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

/// Screens `account` against all `entries` using `vop-core` matching rules.
///
/// Checks every alias of every entry matching `account.party_type` (both
/// natural-person aliases and enterprise aliases) and returns the highest
/// severity hit (`Blocked` > `Review` > `Clear`), breaking ties by score.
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
        if entry.party_type != account.party_type {
            continue;
        }
        for alias in &entry.names {
            let holder = AccountHolderRecord {
                legal_name: alias.clone(),
                party_type: entry.party_type,
                trading_names: Vec::new(),
            };
            let res = match_payee(&account.holder_name, &holder, rules);
            let decision = match res.outcome {
                MatchOutcome::Match => SanctionsDecision::Blocked,
                MatchOutcome::CloseMatch => SanctionsDecision::Review,
                MatchOutcome::NoMatch | MatchOutcome::NotPossible => SanctionsDecision::Clear,
            };
            if decision > best_decision
                || (decision == best_decision
                    && decision != SanctionsDecision::Clear
                    && res.score > best_score)
            {
                best_decision = decision;
                best_score = res.score;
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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::parser::{SAMPLE_EU_SANCTIONS_XML, parse_eu_sanctions_xml};

    #[test]
    fn hash_iban_matches_cross_language_golden_vector() {
        // Golden vector verified against Go `sanctions.HashIBAN("ES7921000813610123456789")`.
        let h1 = hash_iban("es79 2100 0813 6101 2345 6789");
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
    fn screens_exact_diacritic_alias_enterprise_review_and_clean_accounts() {
        let list = parse_eu_sanctions_xml(SAMPLE_EU_SANCTIONS_XML).expect("fixture");
        let rules = MatchingRules::embedded_default();

        // Exact match with diacritic/ligature folding (Hans-Jürgen Weiß -> Hans Juergen Weiss).
        let blocked_person = screen_account(
            &CustomerAccount {
                id: Uuid::new_v4(),
                iban: "DE89370400440532013000".into(),
                holder_name: "Hans-Juergen Weiss".into(),
                party_type: PartyType::NaturalPerson,
            },
            &list.entries,
            &rules,
        );
        assert_eq!(blocked_person.decision, SanctionsDecision::Blocked);
        assert_eq!(blocked_person.matched_entry_id, "EU.9003.42");
        assert_eq!(blocked_person.decision.pg_enum(), "blocked");

        // Sanctioned enterprise matched via short alias ("Meridian Maritime").
        let blocked_corp = screen_account(
            &CustomerAccount {
                id: Uuid::new_v4(),
                iban: "ES9121000418450200051332".into(),
                holder_name: "Meridian Maritime S.A.".into(),
                party_type: PartyType::LegalEntity,
            },
            &list.entries,
            &rules,
        );
        assert_eq!(blocked_corp.decision, SanctionsDecision::Blocked);
        assert_eq!(blocked_corp.matched_entry_id, "EU.9004.77");

        // Close match (omitted second surname vs "Alejandra Núñez-Vázquez") triggers REVIEW.
        let review_person = screen_account(
            &CustomerAccount {
                id: Uuid::new_v4(),
                iban: "ES7921000813610123456789".into(),
                holder_name: "Alejandra Núñez".into(),
                party_type: PartyType::NaturalPerson,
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
                party_type: PartyType::NaturalPerson,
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
