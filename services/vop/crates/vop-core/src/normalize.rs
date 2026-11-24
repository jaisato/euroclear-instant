//! UTF-8 Latin normalisation, European diacritic folding, honorific/stopword
//! stripping and tokenisation for EPC Verification of Payee (VoP).

use crate::legal::{LegalForm, strip_trailing_legal_form};
use serde::{Deserialize, Serialize};
use unicode_normalization::UnicodeNormalization;

/// Leading personal titles stripped during core token extraction.
const HONORIFIC_TITLES: &[&str] = &[
    "DON", "DONA", "DNA", "SR", "SRA", "SRTA", "DR", "DRA", "MR", "MRS", "MS", "MISS", "PROF",
    "ING", "LIC", "HERR", "FRAU", "MME", "MLLE", "MONSIEUR", "MADAME", "SIG", "SIGRA", "DOTT",
];

/// Connector stopwords dropped when building `core_tokens` (while preserved in
/// `tokens` so exact matching can still see them).
const STOPWORDS: &[&str] = &[
    "DE", "DEL", "LA", "LAS", "LOS", "EL", "Y", "E", "VAN", "VON", "DER", "DEN", "DA", "DO", "DOS",
    "DAS", "DI", "DU", "LE", "LES", "DES", "UND", "AND", "ET",
];

/// Normalised representation of a payee or account-holder name.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct NormalizedName {
    /// Folded uppercase ASCII Latin string with single-space separated tokens.
    pub canonical: String,
    /// All tokens from `canonical` (including titles, stopwords and legal form).
    pub tokens: Vec<String>,
    /// Business/person core tokens after removing trailing legal form, leading
    /// titles and connector stopwords.
    pub core_tokens: Vec<String>,
    /// `core_tokens` joined by a single space.
    pub core: String,
    /// Extracted trailing European legal form, if recognised.
    pub legal_form: Option<LegalForm>,
}

/// Folds any UTF-8 string into uppercase ASCII tokens compatible with the EPC
/// limited Latin character set:
/// - Expands European ligatures & non-decomposing letters (`ß`→`SS`, `æ`→`AE`,
///   `œ`→`OE`, `ø`→`O`, `ł`→`L`, `đ`/`ð`→`D`, `þ`→`TH`, `ı`→`I`).
/// - Applies NFKD decomposition and strips combining diacritical marks
///   (`ñ`→`N`, `á/é/í/ó/ú/ü`→`A/E/I/O/U`, `ç`→`C`, `č/š/ž`→`C/S/Z`).
/// - Removes apostrophes inside words (`O'Connor` → `OCONNOR`).
/// - Converts remaining punctuation and separators into single spaces.
#[must_use]
pub fn fold_latin(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    let mut prev_space = true;

    let push_space = |buf: &mut String, prev: &mut bool| {
        if !*prev {
            buf.push(' ');
            *prev = true;
        }
    };
    let push_ascii_upper = |buf: &mut String, s: &str, prev: &mut bool| {
        buf.push_str(s);
        *prev = false;
    };

    for ch in input.chars() {
        match ch {
            // Non-decomposing European Latin letters & ligatures.
            'ß' | 'ẞ' => push_ascii_upper(&mut out, "SS", &mut prev_space),
            'æ' | 'Æ' => push_ascii_upper(&mut out, "AE", &mut prev_space),
            'œ' | 'Œ' => push_ascii_upper(&mut out, "OE", &mut prev_space),
            'ø' | 'Ø' => push_ascii_upper(&mut out, "O", &mut prev_space),
            'ł' | 'Ł' => push_ascii_upper(&mut out, "L", &mut prev_space),
            'đ' | 'Đ' | 'ð' | 'Ð' => push_ascii_upper(&mut out, "D", &mut prev_space),
            'þ' | 'Þ' => push_ascii_upper(&mut out, "TH", &mut prev_space),
            'ı' => push_ascii_upper(&mut out, "I", &mut prev_space),
            // Join apostrophes inside surnames (O'Connor, D'Angelo).
            '\'' | '\u{2019}' | '\u{2018}' | '`' => {}
            _ => {
                for decomposed in ch.nfkd() {
                    if is_combining_mark(decomposed) {
                        continue;
                    }
                    if decomposed.is_ascii_alphanumeric() {
                        out.push(decomposed.to_ascii_uppercase());
                        prev_space = false;
                    } else {
                        push_space(&mut out, &mut prev_space);
                    }
                }
            }
        }
    }

    if out.ends_with(' ') {
        out.pop();
    }
    out
}

/// Normalises `input` into canonical Latin tokens, extracted legal form and
/// core tokens ready for VoP similarity scoring.
#[must_use]
pub fn normalize_name(input: &str) -> NormalizedName {
    let canonical = fold_latin(input);
    let tokens: Vec<String> = canonical.split_whitespace().map(str::to_owned).collect();

    let (without_legal, legal_form) = strip_trailing_legal_form(&tokens);

    // Strip leading honorific titles (e.g. "Sr. Dr. Juan" -> "Juan") while
    // keeping at least one token.
    let mut start = 0;
    while start + 1 < without_legal.len()
        && HONORIFIC_TITLES.contains(&without_legal[start].as_str())
    {
        start += 1;
    }
    let without_titles = &without_legal[start..];

    let filtered: Vec<String> = without_titles
        .iter()
        .filter(|tok| !STOPWORDS.contains(&tok.as_str()))
        .cloned()
        .collect();

    // Never collapse a non-empty name into zero core tokens (e.g. "De La").
    let core_tokens = if filtered.is_empty() {
        without_titles.to_vec()
    } else {
        filtered
    };
    let core = core_tokens.join(" ");

    NormalizedName {
        canonical,
        tokens,
        core_tokens,
        core,
        legal_form,
    }
}

const fn is_combining_mark(c: char) -> bool {
    matches!(
        c,
        '\u{0300}'..='\u{036F}'
            | '\u{1AB0}'..='\u{1AFF}'
            | '\u{1DC0}'..='\u{1DFF}'
            | '\u{20D0}'..='\u{20FF}'
            | '\u{FE20}'..='\u{FE2F}'
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    #[test]
    fn folds_spanish_and_european_diacritics_and_ligatures() {
        assert_eq!(fold_latin("José María Núñez-Peña"), "JOSE MARIA NUNEZ PENA");
        assert_eq!(fold_latin("Müller & Weiß GmbH"), "MULLER WEISS GMBH");
        assert_eq!(fold_latin("Søren Ærø Łukasz"), "SOREN AERO LUKASZ");
        assert_eq!(fold_latin("François Cœur d'Or"), "FRANCOIS COEUR DOR");
        assert_eq!(
            fold_latin("Đorđe Þórsson İstanbul"),
            "DORDE THORSSON ISTANBUL"
        );
        assert_eq!(fold_latin("Seán O’Connor"), "SEAN OCONNOR");
    }

    #[test]
    fn normalises_natural_persons_with_titles_and_stopwords() {
        let n = normalize_name("Sr. Dr. María de la Cruz y Peña");
        assert_eq!(n.canonical, "SR DR MARIA DE LA CRUZ Y PENA");
        assert_eq!(n.core, "MARIA CRUZ PENA");
        assert_eq!(n.legal_form, None);

        let nl = normalize_name("Jan van der Berg");
        assert_eq!(nl.core, "JAN BERG");
    }

    #[test]
    fn normalises_legal_entities_across_formats() {
        let a = normalize_name("Construcciones Ibéricas, S.L.");
        let b = normalize_name("CONSTRUCCIONES IBERICAS SL");
        let c = normalize_name("Construcciones Ibericas Sociedad Limitada");
        assert_eq!(a.core, "CONSTRUCCIONES IBERICAS");
        assert_eq!(a.core, b.core);
        assert_eq!(a.core, c.core);
        assert_eq!(a.legal_form, Some(LegalForm::SL));
        assert_eq!(b.legal_form, Some(LegalForm::SL));
        assert_eq!(c.legal_form, Some(LegalForm::SL));
    }

    #[test]
    fn preserves_tokens_if_all_would_be_stopwords() {
        let n = normalize_name("De La");
        assert_eq!(n.core, "DE LA");
        let empty = normalize_name("   ---   ");
        assert_eq!(empty.canonical, "");
        assert!(empty.core_tokens.is_empty());
    }

    proptest! {
        #[test]
        fn fold_latin_is_idempotent_and_ascii_clean(s in "\\PC{0,128}") {
            let folded = fold_latin(&s);
            prop_assert_eq!(fold_latin(&folded), folded.clone());
            prop_assert!(!folded.starts_with(' '));
            prop_assert!(!folded.ends_with(' '));
            prop_assert!(!folded.contains("  "));
            prop_assert!(folded.chars().all(|c| c.is_ascii_uppercase() || c.is_ascii_digit() || c == ' '));
        }

        #[test]
        fn normalize_name_never_panics_and_core_is_subset(s in "\\PC{0,128}") {
            let n = normalize_name(&s);
            prop_assert!(n.core_tokens.len() <= n.tokens.len());
            if !n.tokens.is_empty() {
                prop_assert!(!n.core_tokens.is_empty());
            }
        }
    }
}
