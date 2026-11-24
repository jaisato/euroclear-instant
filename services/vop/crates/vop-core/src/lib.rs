//! Core domain for EPC Verification of Payee (VoP): outcome codes,
//! European UTF-8 Latin normalisation, legal-entity handling and similarity matching.

pub mod legal;
pub mod matcher;
pub mod normalize;
pub mod rules;
pub mod similarity;

pub use legal::LegalForm;
pub use matcher::{AccountHolderRecord, MatchResult, match_payee};
pub use normalize::{NormalizedName, fold_latin, normalize_name};
pub use rules::{MatchingRules, RulesError};

use serde::{Deserialize, Serialize};
use std::{fmt, str::FromStr};

/// Distinguishes natural persons from legal entities during VoP matching.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum PartyType {
    /// Individual account holder.
    NaturalPerson,
    /// Company, association or public entity.
    LegalEntity,
}

/// Result of a payee name verification, using the EPC VoP API codes.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum MatchOutcome {
    /// The provided name matches the account holder name.
    #[serde(rename = "MTCH")]
    Match,
    /// The name is close; the actual holder name is suggested to the payer.
    #[serde(rename = "CMTC")]
    CloseMatch,
    /// The name does not match the account holder.
    #[serde(rename = "NMTC")]
    NoMatch,
    /// Verification was not possible (e.g. responding PSP unavailable).
    #[serde(rename = "NOAP")]
    NotPossible,
}

impl MatchOutcome {
    /// Every outcome, in EPC order.
    pub const ALL: [Self; 4] = [
        Self::Match,
        Self::CloseMatch,
        Self::NoMatch,
        Self::NotPossible,
    ];

    /// Four-letter EPC code for the outcome.
    #[must_use]
    pub const fn code(self) -> &'static str {
        match self {
            Self::Match => "MTCH",
            Self::CloseMatch => "CMTC",
            Self::NoMatch => "NMTC",
            Self::NotPossible => "NOAP",
        }
    }

    /// Whether the payer must explicitly acknowledge a warning before
    /// authorising the transfer (anything other than a full match).
    #[must_use]
    pub const fn requires_payer_acknowledgement(self) -> bool {
        !matches!(self, Self::Match)
    }
}

impl fmt::Display for MatchOutcome {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.code())
    }
}

/// Error returned when parsing an unknown outcome code.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
#[error("unknown VoP outcome code: {0:?}")]
pub struct UnknownOutcome(pub String);

/// Lenient parsing for human/config input (case-insensitive, trimmed).
/// Wire payloads use serde, which is intentionally strict: the EPC API
/// mandates exact upper-case codes.
impl FromStr for MatchOutcome {
    type Err = UnknownOutcome;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::ALL
            .into_iter()
            .find(|o| o.code().eq_ignore_ascii_case(s.trim()))
            .ok_or_else(|| UnknownOutcome(s.to_owned()))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn codes_round_trip_through_display_and_from_str() {
        for outcome in MatchOutcome::ALL {
            assert_eq!(outcome.to_string().parse::<MatchOutcome>(), Ok(outcome));
        }
    }

    #[test]
    fn parsing_is_case_insensitive_and_trims() {
        assert_eq!(
            " cmtc ".parse::<MatchOutcome>(),
            Ok(MatchOutcome::CloseMatch)
        );
    }

    #[test]
    fn unknown_code_is_rejected() {
        let err = "MAYBE".parse::<MatchOutcome>().expect_err("must fail");
        assert_eq!(err, UnknownOutcome("MAYBE".into()));
        assert_eq!(err.to_string(), "unknown VoP outcome code: \"MAYBE\"");
    }

    #[test]
    fn only_full_match_skips_acknowledgement() {
        let needing: Vec<_> = MatchOutcome::ALL
            .into_iter()
            .filter(|o| o.requires_payer_acknowledgement())
            .collect();
        assert_eq!(
            needing,
            vec![
                MatchOutcome::CloseMatch,
                MatchOutcome::NoMatch,
                MatchOutcome::NotPossible
            ]
        );
    }

    #[test]
    fn serde_uses_epc_codes() {
        let json = serde_json::to_string(&MatchOutcome::NoMatch).expect("serialize");
        assert_eq!(json, "\"NMTC\"");
        let back: MatchOutcome = serde_json::from_str("\"NOAP\"").expect("deserialize");
        assert_eq!(back, MatchOutcome::NotPossible);
    }
}
