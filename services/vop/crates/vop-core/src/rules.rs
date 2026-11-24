//! Parameterised VoP matching rules loaded from `vop-rules.toml` (ADR-0005).

use serde::{Deserialize, Serialize};

/// Embedded default rules shipped with the binary.
pub const DEFAULT_RULES_TOML: &str = include_str!("../../../vop-rules.toml");

/// Full rule set controlling VoP scoring and decision thresholds.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MatchingRules {
    /// Human-readable rule set version (logged in audit trails).
    pub version: String,
    /// Thresholds for natural persons.
    pub natural_person: NaturalPersonRules,
    /// Thresholds for legal entities.
    pub legal_entity: LegalEntityRules,
    /// Blending weights for similarity components.
    pub weights: SimilarityWeights,
}

/// Thresholds for [`crate::PartyType::NaturalPerson`].
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct NaturalPersonRules {
    /// Minimum score for `MTCH`.
    pub match_threshold: f64,
    /// Minimum score for `CMTC`.
    pub close_match_threshold: f64,
    /// Minimum score on a full anchor token when matching an initial.
    pub initial_anchor_min_score: f64,
    /// Similarity score credited when a single-letter initial matches a token prefix.
    pub initial_match_score: f64,
    /// Lowest per-token similarity allowed for a `MTCH` outcome.
    pub min_token_score_for_match: f64,
    /// Lowest per-token similarity allowed for a `CMTC` outcome (anti-enumeration guard).
    pub min_token_score_for_close: f64,
}

/// Thresholds for [`crate::PartyType::LegalEntity`].
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct LegalEntityRules {
    /// Minimum score for `MTCH`.
    pub match_threshold: f64,
    /// Minimum score for `CMTC`.
    pub close_match_threshold: f64,
    /// Score penalty when query and holder specify conflicting legal forms.
    pub legal_form_mismatch_penalty: f64,
    /// Lowest per-token similarity allowed for a `MTCH` outcome.
    pub min_token_score_for_match: f64,
    /// Lowest per-token similarity allowed for a `CMTC` outcome (anti-enumeration guard).
    pub min_token_score_for_close: f64,
}

/// Weights combining the three similarity signals.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct SimilarityWeights {
    /// Weight of the bipartite token-set similarity.
    pub token_set: f64,
    /// Weight of whole-string Jaro-Winkler similarity.
    pub jaro_winkler: f64,
    /// Weight of whole-string Damerau-Levenshtein similarity.
    pub damerau_levenshtein: f64,
    /// Bonus added to a token pair whose Spanish/European phonetic keys match.
    pub phonetic_bonus: f64,
}

/// Errors returned when parsing or validating a [`MatchingRules`] file.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum RulesError {
    /// TOML syntax or schema error.
    #[error("failed to parse VoP rules TOML: {0}")]
    Parse(String),
    /// Thresholds or weights violate required invariants.
    #[error("invalid VoP rules: {0}")]
    Invalid(String),
}

impl MatchingRules {
    /// Loads the embedded default rule set from `vop-rules.toml`.
    ///
    /// # Panics
    /// Panics only if the compile-time embedded `vop-rules.toml` is broken
    /// (verified by unit tests).
    #[must_use]
    pub fn embedded_default() -> Self {
        Self::from_toml(DEFAULT_RULES_TOML).expect("embedded vop-rules.toml must be valid")
    }

    /// Parses and validates rules from a TOML string.
    pub fn from_toml(raw: &str) -> Result<Self, RulesError> {
        let rules: Self = toml::from_str(raw).map_err(|err| RulesError::Parse(err.to_string()))?;
        rules.validate()?;
        Ok(rules)
    }

    /// Checks threshold ordering, unit-interval bounds (rejecting NaN) and weight normalisation.
    pub fn validate(&self) -> Result<(), RulesError> {
        if self.version.trim().is_empty() {
            return Err(RulesError::Invalid("version must not be empty".into()));
        }
        check_pair(
            "natural_person",
            self.natural_person.close_match_threshold,
            self.natural_person.match_threshold,
        )?;
        check_pair(
            "legal_entity",
            self.legal_entity.close_match_threshold,
            self.legal_entity.match_threshold,
        )?;
        for (name, val) in [
            (
                "natural_person.initial_anchor_min_score",
                self.natural_person.initial_anchor_min_score,
            ),
            (
                "natural_person.initial_match_score",
                self.natural_person.initial_match_score,
            ),
            (
                "natural_person.min_token_score_for_match",
                self.natural_person.min_token_score_for_match,
            ),
            (
                "natural_person.min_token_score_for_close",
                self.natural_person.min_token_score_for_close,
            ),
            (
                "legal_entity.legal_form_mismatch_penalty",
                self.legal_entity.legal_form_mismatch_penalty,
            ),
            (
                "legal_entity.min_token_score_for_match",
                self.legal_entity.min_token_score_for_match,
            ),
            (
                "legal_entity.min_token_score_for_close",
                self.legal_entity.min_token_score_for_close,
            ),
            ("weights.phonetic_bonus", self.weights.phonetic_bonus),
        ] {
            if !(0.0..=1.0).contains(&val) {
                return Err(RulesError::Invalid(format!(
                    "{name} must be in [0.0, 1.0] (got {val})"
                )));
            }
        }
        let weight_sum =
            self.weights.token_set + self.weights.jaro_winkler + self.weights.damerau_levenshtein;
        let weights_valid = (0.0..=1.0).contains(&self.weights.token_set)
            && (0.0..=1.0).contains(&self.weights.jaro_winkler)
            && (0.0..=1.0).contains(&self.weights.damerau_levenshtein)
            && (weight_sum - 1.0).abs() <= 1e-6;
        if !weights_valid {
            return Err(RulesError::Invalid(format!(
                "weights must be finite, non-negative and sum to 1.0 (got {weight_sum:.4})"
            )));
        }
        Ok(())
    }
}

fn check_pair(name: &str, close: f64, full: f64) -> Result<(), RulesError> {
    if !(0.0 < close && close < full && full <= 1.0) {
        return Err(RulesError::Invalid(format!(
            "{name} requires 0 < close_match ({close}) < match ({full}) <= 1"
        )));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn embedded_rules_parse_and_validate() {
        let r = MatchingRules::embedded_default();
        assert_eq!(r.version, "2.0.0-sim");
        assert!(r.natural_person.close_match_threshold < r.natural_person.match_threshold);
        assert!(r.legal_entity.close_match_threshold < r.legal_entity.match_threshold);
    }

    #[test]
    fn invalid_toml_and_broken_invariants_are_rejected() {
        assert!(matches!(
            MatchingRules::from_toml("not = [valid"),
            Err(RulesError::Parse(_))
        ));

        let mut bad = MatchingRules::embedded_default();
        bad.version = "  ".into();
        assert!(matches!(bad.validate(), Err(RulesError::Invalid(_))));

        let mut bad_thr = MatchingRules::embedded_default();
        bad_thr.natural_person.close_match_threshold = 0.96;
        assert!(matches!(bad_thr.validate(), Err(RulesError::Invalid(_))));

        let mut bad_w = MatchingRules::embedded_default();
        bad_w.weights.token_set = 0.9;
        assert!(matches!(bad_w.validate(), Err(RulesError::Invalid(_))));

        let mut nan_w = MatchingRules::embedded_default();
        nan_w.weights.token_set = f64::NAN;
        assert!(matches!(nan_w.validate(), Err(RulesError::Invalid(_))));

        let mut neg_pen = MatchingRules::embedded_default();
        neg_pen.legal_entity.legal_form_mismatch_penalty = -0.1;
        assert!(matches!(neg_pen.validate(), Err(RulesError::Invalid(_))));
    }
}
