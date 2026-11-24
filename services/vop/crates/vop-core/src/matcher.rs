//! EPC Verification of Payee (VoP) matching engine.
//!
//! Combines European Latin normalisation, legal-form awareness, trade-name
//! lookup, bipartite token-set matching (with initials for natural persons),
//! Jaro-Winkler, Damerau-Levenshtein and Spanish/European phonetics.
//!
//! Privacy invariant: `suggested_name` is populated **only** for `CMTC`
//! (Close Match), never for `NMTC` (No Match), to prevent IBAN enumeration.

use crate::{
    MatchOutcome, PartyType,
    normalize::{NormalizedName, normalize_name},
    rules::MatchingRules,
    similarity::{damerau_levenshtein_sim, jaro_winkler, phonetic_key},
};
use serde::{Deserialize, Serialize};

/// Account holder data stored by the responding PSP.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct AccountHolderRecord {
    /// Official legal name registered on the IBAN.
    pub legal_name: String,
    /// Whether the holder is a natural person or a legal entity.
    pub party_type: PartyType,
    /// Optional commercial / DBA names registered for a legal entity.
    #[serde(default)]
    pub trading_names: Vec<String>,
}

/// Output of a VoP name comparison.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MatchResult {
    /// EPC VoP outcome (`MTCH`, `CMTC`, `NMTC`).
    pub outcome: MatchOutcome,
    /// Deterministic similarity score in `[0.0, 1.0]`.
    pub score: f64,
    /// Real account-holder legal name returned **only** on `CMTC`.
    pub suggested_name: Option<String>,
    /// Whether the best match came from a registered trading/commercial name.
    pub matched_via_trading_name: bool,
    /// Short audit reason explaining the decision.
    pub reason: String,
}

/// Hard input bounds protecting the <5 ms SLA against O(N*M) CPU DoS
/// while accommodating any valid 140-character UTF-8 ISO 20022 name (<= 560 bytes).
const MAX_QUERY_BYTES: usize = 560;
const MAX_QUERY_TOKENS: usize = 32;

/// Matches a payer-supplied `query_name` against `record` using `rules`.
#[must_use]
pub fn match_payee(
    query_name: &str,
    record: &AccountHolderRecord,
    rules: &MatchingRules,
) -> MatchResult {
    if query_name.len() > MAX_QUERY_BYTES {
        return no_match(0.0, "input_too_long");
    }
    let query = normalize_name(query_name, record.party_type);
    let legal = normalize_name(&record.legal_name, record.party_type);

    // Non-Latin, blank or absurdly tokenised inputs never match.
    if query.core_tokens.is_empty() || legal.core_tokens.is_empty() {
        return no_match(0.0, "empty_after_normalisation");
    }
    if query.core_tokens.len() > MAX_QUERY_TOKENS {
        return no_match(0.0, "input_too_long");
    }

    let mut best = score_candidate(&query, &legal, record.party_type, rules, false);

    if record.party_type == PartyType::LegalEntity {
        for trade in &record.trading_names {
            let mut norm_trade = normalize_name(trade, PartyType::LegalEntity);
            if norm_trade.core_tokens.is_empty() {
                continue;
            }
            // Trading names normally omit the legal form; inherit the entity's
            // legal form so conflicting suffixes ("Inditex S.L." vs "... S.A.")
            // are flagged as CMTC instead of MTCH.
            if norm_trade.legal_form.is_none() {
                norm_trade.legal_form = legal.legal_form;
            }
            let cand = score_candidate(&query, &norm_trade, PartyType::LegalEntity, rules, true);
            if cand.score > best.score {
                best = cand;
            }
        }
    }

    classify(best, &record.legal_name, record.party_type, rules)
}

#[derive(Debug)]
struct CandidateEval {
    score: f64,
    min_query_token: f64,
    exact_core: bool,
    used_initial: bool,
    subset_omission: bool,
    legal_form_conflict: bool,
    via_trading_name: bool,
}

fn score_candidate(
    query: &NormalizedName,
    holder: &NormalizedName,
    party_type: PartyType,
    rules: &MatchingRules,
    via_trading_name: bool,
) -> CandidateEval {
    let legal_form_conflict = matches!(
        (query.legal_form, holder.legal_form),
        (Some(q), Some(h)) if q != h
    );

    if query.core == holder.core {
        let penalty = if legal_form_conflict {
            rules.legal_entity.legal_form_mismatch_penalty
        } else {
            0.0
        };
        return CandidateEval {
            score: (1.0 - penalty).clamp(0.0, 1.0),
            min_query_token: 1.0,
            exact_core: true,
            used_initial: false,
            subset_omission: false,
            legal_form_conflict,
            via_trading_name,
        };
    }

    let tok_eval = score_tokens(&query.core_tokens, &holder.core_tokens, party_type, rules);

    let jw = jaro_winkler(&query.core, &holder.core);
    let dl = damerau_levenshtein_sim(&query.core, &holder.core);

    // Order-independent full-string comparison (e.g. "Garcia Juan" vs "Juan Garcia").
    let q_sorted = sorted_join(&query.core_tokens);
    let h_sorted = sorted_join(&holder.core_tokens);
    let jw_best = jw.max(jaro_winkler(&q_sorted, &h_sorted));
    let dl_best = dl.max(damerau_levenshtein_sim(&q_sorted, &h_sorted));

    let w = &rules.weights;
    let mut blended =
        w.token_set * tok_eval.score + w.jaro_winkler * jw_best + w.damerau_levenshtein * dl_best;

    // Initials or omitted second surname ("Juan Garcia" vs "Juan Garcia Lopez"):
    // whole-string JW/DL drops due to length difference, so honour strong token evidence.
    if tok_eval.used_initial || tok_eval.subset_omission {
        blended = blended.max(tok_eval.score);
    }

    if legal_form_conflict {
        blended -= rules.legal_entity.legal_form_mismatch_penalty;
    }

    CandidateEval {
        score: blended.clamp(0.0, 1.0),
        min_query_token: tok_eval.min_query_token,
        exact_core: false,
        used_initial: tok_eval.used_initial,
        subset_omission: tok_eval.subset_omission,
        legal_form_conflict,
        via_trading_name,
    }
}

struct TokenEval {
    score: f64,
    min_query_token: f64,
    used_initial: bool,
    subset_omission: bool,
}

fn score_tokens(
    q_tokens: &[String],
    h_tokens: &[String],
    party_type: PartyType,
    rules: &MatchingRules,
) -> TokenEval {
    let allow_initials = party_type == PartyType::NaturalPerson;
    let mut candidates: Vec<(f64, usize, usize, bool)> =
        Vec::with_capacity(q_tokens.len() * h_tokens.len());

    for (qi, qt) in q_tokens.iter().enumerate() {
        for (hi, ht) in h_tokens.iter().enumerate() {
            let (sim, is_init) = token_similarity(qt, ht, allow_initials, rules);
            candidates.push((sim, qi, hi, is_init));
        }
    }
    // Greedy highest-score bipartite assignment.
    candidates.sort_by(|a, b| b.0.total_cmp(&a.0));

    let mut q_used = vec![false; q_tokens.len()];
    let mut h_used = vec![false; h_tokens.len()];
    let mut matched_scores = Vec::with_capacity(q_tokens.len().min(h_tokens.len()));
    let mut has_full_anchor = false;
    let mut used_initial = false;

    for (sim, qi, hi, is_init) in candidates {
        if q_used[qi] || h_used[hi] {
            continue;
        }
        q_used[qi] = true;
        h_used[hi] = true;
        if is_init {
            used_initial = true;
        } else if q_tokens[qi].len() >= 3 && sim >= rules.natural_person.initial_anchor_min_score {
            has_full_anchor = true;
        }
        matched_scores.push(sim);
    }

    // Initials alone (without a strong full surname anchor) must never match.
    if used_initial && !has_full_anchor {
        return TokenEval {
            score: 0.0,
            min_query_token: 0.0,
            used_initial: false,
            subset_omission: false,
        };
    }

    let matched_sum: f64 = matched_scores.iter().sum();
    let min_query_token = if matched_scores.len() < q_tokens.len() {
        0.0
    } else {
        matched_scores.iter().copied().fold(f64::INFINITY, f64::min)
    };

    // Detect Spanish omitted second surname / middle name:
    // query has >= 2 full tokens (no initial substitution), strictly fewer than holder,
    // and EVERY query token strongly matches a holder token (e.g. "Juan Garcia" vs
    // "Juan Garcia Lopez").
    let subset_omission = !used_initial
        && q_tokens.len() >= 2
        && q_tokens.len() < h_tokens.len()
        && min_query_token >= 0.88;

    let denom = if subset_omission {
        // Lightly penalise omitted trailing surname so it lands in CMTC rather than NMTC.
        (q_tokens.len() as f64) + 0.35 * ((h_tokens.len() - q_tokens.len()) as f64)
    } else {
        q_tokens.len().max(h_tokens.len()) as f64
    };

    let score = matched_sum / denom;

    TokenEval {
        score,
        min_query_token,
        used_initial,
        subset_omission,
    }
}

fn token_similarity(a: &str, b: &str, allow_initials: bool, rules: &MatchingRules) -> (f64, bool) {
    if a == b {
        return (1.0, false);
    }
    if allow_initials && is_initial_pair(a, b) {
        return (rules.natural_person.initial_match_score, true);
    }
    let jw = jaro_winkler(a, b);
    let dl = damerau_levenshtein_sim(a, b);
    let mut sim = 0.65 * jw + 0.35 * dl;

    if a.len() >= 3 && b.len() >= 3 && phonetic_key(a) == phonetic_key(b) {
        sim = (sim + rules.weights.phonetic_bonus).min(0.96);
    }
    (sim, false)
}

fn is_initial_pair(a: &str, b: &str) -> bool {
    let (short, long) = if a.len() <= b.len() { (a, b) } else { (b, a) };
    short.len() == 1 && long.len() >= 2 && long.as_bytes()[0] == short.as_bytes()[0]
}

fn sorted_join(tokens: &[String]) -> String {
    let mut copy: Vec<&str> = tokens.iter().map(String::as_str).collect();
    copy.sort_unstable();
    copy.join(" ")
}

fn classify(
    eval: CandidateEval,
    legal_name: &str,
    party_type: PartyType,
    rules: &MatchingRules,
) -> MatchResult {
    let (match_thr, close_thr, min_tok_match, min_tok_close) = match party_type {
        PartyType::NaturalPerson => (
            rules.natural_person.match_threshold,
            rules.natural_person.close_match_threshold,
            rules.natural_person.min_token_score_for_match,
            rules.natural_person.min_token_score_for_close,
        ),
        PartyType::LegalEntity => (
            rules.legal_entity.match_threshold,
            rules.legal_entity.close_match_threshold,
            rules.legal_entity.min_token_score_for_match,
            rules.legal_entity.min_token_score_for_close,
        ),
    };

    // Anti-fraud / anti-enumeration gate: if any query token failed to match
    // (e.g. different first name or extra spoof word), refuse both MTCH and CMTC
    // so the real account-holder name is never leaked.
    if eval.min_query_token < min_tok_close {
        return no_match(eval.score.min(close_thr - 0.05), "unmatched_query_token");
    }

    // Initials, omitted surnames or conflicting legal forms require payer confirmation (CMTC).
    let force_close = eval.used_initial || eval.subset_omission || eval.legal_form_conflict;

    if !force_close && eval.score >= match_thr && eval.min_query_token >= min_tok_match {
        let reason = if eval.via_trading_name {
            "trading_name_match"
        } else if eval.exact_core {
            "exact_normalised_match"
        } else {
            "high_similarity_match"
        };
        return MatchResult {
            outcome: MatchOutcome::Match,
            score: eval.score,
            suggested_name: None,
            matched_via_trading_name: eval.via_trading_name,
            reason: reason.into(),
        };
    }

    if eval.score >= close_thr {
        let reason = if eval.legal_form_conflict {
            "legal_form_mismatch"
        } else if eval.used_initial {
            "initial_match"
        } else if eval.subset_omission {
            "partial_name_match"
        } else {
            "close_similarity"
        };
        return MatchResult {
            outcome: MatchOutcome::CloseMatch,
            score: eval.score,
            suggested_name: Some(legal_name.to_owned()),
            matched_via_trading_name: eval.via_trading_name,
            reason: reason.into(),
        };
    }

    no_match(eval.score, "below_threshold")
}

fn no_match(score: f64, reason: &str) -> MatchResult {
    MatchResult {
        outcome: MatchOutcome::NoMatch,
        score,
        suggested_name: None,
        matched_via_trading_name: false,
        reason: reason.into(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn rules() -> MatchingRules {
        MatchingRules::embedded_default()
    }

    fn person(name: &str) -> AccountHolderRecord {
        AccountHolderRecord {
            legal_name: name.into(),
            party_type: PartyType::NaturalPerson,
            trading_names: vec![],
        }
    }

    fn company(name: &str, trading: &[&str]) -> AccountHolderRecord {
        AccountHolderRecord {
            legal_name: name.into(),
            party_type: PartyType::LegalEntity,
            trading_names: trading.iter().map(|s| (*s).to_owned()).collect(),
        }
    }

    #[test]
    fn exact_diacritics_reordering_and_legal_form_match() {
        let r = rules();
        let res = match_payee(
            "Jose Maria Nunez Pena",
            &person("José María Núñez Peña"),
            &r,
        );
        assert_eq!(res.outcome, MatchOutcome::Match);
        assert_eq!(res.suggested_name, None);

        let reordered = match_payee("García López, Juan", &person("Juan García López"), &r);
        assert_eq!(reordered.outcome, MatchOutcome::Match);

        let corp = company("Construcciones Ibéricas S.L.", &[]);
        let corp_res = match_payee("Construcciones Ibericas Sociedad Limitada", &corp, &r);
        assert_eq!(corp_res.outcome, MatchOutcome::Match);
    }

    #[test]
    fn close_match_returns_actual_holder_name() {
        let r = rules();
        let holder = person("Juan García López");

        // Adjacent transposition.
        let trans = match_payee("Juan Gracia Lopez", &holder, &r);
        assert!(matches!(
            trans.outcome,
            MatchOutcome::Match | MatchOutcome::CloseMatch
        ));

        // Initial + surname -> CMTC with real name suggested.
        let init = match_payee("J. García López", &holder, &r);
        assert_eq!(init.outcome, MatchOutcome::CloseMatch);
        assert_eq!(init.suggested_name.as_deref(), Some("Juan García López"));

        // Omitted second surname -> CMTC with real name suggested.
        let omitted = match_payee("Juan García", &holder, &r);
        assert_eq!(omitted.outcome, MatchOutcome::CloseMatch);
        assert_eq!(omitted.suggested_name.as_deref(), Some("Juan García López"));

        // Conflicting legal form (SA vs SL) -> CMTC suggesting legal name.
        let sl = company("Soluciones Iberia S.L.", &[]);
        let sa_q = match_payee("Soluciones Iberia S.A.", &sl, &r);
        assert_eq!(sa_q.outcome, MatchOutcome::CloseMatch);
        assert_eq!(
            sa_q.suggested_name.as_deref(),
            Some("Soluciones Iberia S.L.")
        );
    }

    #[test]
    fn trading_name_matches_legal_entity() {
        let r = rules();
        let inditex = company("Industria de Diseño Textil, S.A.", &["Zara", "Inditex"]);
        let res = match_payee("Zara", &inditex, &r);
        assert_eq!(res.outcome, MatchOutcome::Match);
        assert!(res.matched_via_trading_name);

        // Close typo against trading name suggests the legal name.
        let close = match_payee("Indtex", &inditex, &r);
        assert_eq!(close.outcome, MatchOutcome::CloseMatch);
        assert_eq!(
            close.suggested_name.as_deref(),
            Some("Industria de Diseño Textil, S.A.")
        );

        // Conflicting legal form on trading name inherits entity's legal form -> CMTC.
        let wrong_lf = match_payee("Inditex S.L.", &inditex, &r);
        assert_eq!(wrong_lf.outcome, MatchOutcome::CloseMatch);
        assert_eq!(
            wrong_lf.suggested_name.as_deref(),
            Some("Industria de Diseño Textil, S.A.")
        );
    }

    #[test]
    fn fraud_attempts_and_non_latin_return_nmtc_without_leaking_name() {
        let r = rules();
        let holder = person("Juan García López");

        // Different first name with identical surnames -> NMTC (no name leaked).
        let diff_first = match_payee("Pedro García López", &holder, &r);
        assert_eq!(diff_first.outcome, MatchOutcome::NoMatch);
        assert_eq!(diff_first.suggested_name, None);

        // Initial without surname anchor, or initial + omitted 2nd surname -> NMTC.
        let init_only = match_payee("J.", &holder, &r);
        assert_eq!(init_only.outcome, MatchOutcome::NoMatch);
        let init_partial = match_payee("J. García", &holder, &r);
        assert_eq!(init_partial.outcome, MatchOutcome::NoMatch);
        assert_eq!(init_partial.suggested_name, None);

        // Extra spoof token on a real company name -> NMTC (must not leak via CMTC).
        let constr = company("Construcciones Ibéricas S.L.", &[]);
        let extra_tok = match_payee("Construcciones Ibéricas Pay S.L.", &constr, &r);
        assert_eq!(extra_tok.outcome, MatchOutcome::NoMatch);
        assert_eq!(extra_tok.suggested_name, None);

        // Different company sharing a word -> NMTC.
        let iberia = company("Iberia Líneas Aéreas de España S.A.", &["Iberia"]);
        let spoof = match_payee("Iberia Crypto Investment S.L.", &iberia, &r);
        assert_eq!(spoof.outcome, MatchOutcome::NoMatch);
        assert_eq!(spoof.suggested_name, None);

        // Non-Latin script folds to "" -> never matches empty == empty.
        let greek = match_payee("Νίκος Παπαδόπουλος", &person("Γιώργος Κώστας"), &r);
        assert_eq!(greek.outcome, MatchOutcome::NoMatch);
        assert_eq!(greek.suggested_name, None);

        // Oversized adversarial inputs rejected cleanly.
        let huge = "A".repeat(600);
        assert_eq!(
            match_payee(&huge, &holder, &r).outcome,
            MatchOutcome::NoMatch
        );
        let many_tokens = vec!["A"; 40].join(" ");
        assert_eq!(
            match_payee(&many_tokens, &holder, &r).outcome,
            MatchOutcome::NoMatch
        );
    }
}
