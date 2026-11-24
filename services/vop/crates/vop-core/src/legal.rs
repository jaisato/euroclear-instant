//! Canonical European legal entity forms recognised during EPC VoP
//! normalisation (EPC288-23 recommendations).

use serde::{Deserialize, Serialize};
use std::fmt;

/// Canonical legal form extracted from a business name.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum LegalForm {
    /// Spanish Sociedad Limitada (`S.L.`, `S.L.U.`, `S.L.N.E.`, `Sociedad Limitada`).
    SL,
    /// Spanish / French / Portuguese / Belgian / Swiss Sociedad Anónima (`S.A.`, `S.A.U.`).
    SA,
    /// German / Austrian / Swiss Gesellschaft mit beschränkter Haftung (`GmbH`, `UG`, `GmbH & Co. KG`).
    GmbH,
    /// German / Austrian / Swiss Aktiengesellschaft (`AG`).
    AG,
    /// German / Austrian Kommanditgesellschaft / Offene Handelsgesellschaft (`KG`, `OHG`).
    KG,
    /// Dutch / Belgian Besloten Vennootschap (`B.V.`).
    BV,
    /// Dutch / Belgian Naamloze Vennootschap (`N.V.`).
    NV,
    /// Dutch Vennootschap onder firma (`V.O.F.`).
    VOF,
    /// French / Luxembourg Société à responsabilité limitée (`S.A.R.L.`, `E.U.R.L.`).
    SARL,
    /// French Société par actions simplifiée (`S.A.S.`, `S.A.S.U.`).
    SAS,
    /// Italian Società per Azioni (`S.p.A.`).
    SpA,
    /// Italian Società a responsabilità limitata (`S.r.l.`, `S.r.l.s.`).
    Srl,
    /// Italian / French Société en nom collectif (`S.n.c.`).
    SNC,
    /// Portuguese Sociedade por Quotas (`Lda.`).
    Lda,
    /// UK / Irish Private Limited Company (`Ltd`, `Limited`).
    Ltd,
    /// UK / Irish Public Limited Company (`PLC`).
    PLC,
    /// Polish Spółka z ograniczoną odpowiedzialnością (`Sp. z o.o.`).
    SpZoo,
    /// Cooperative (`S.Coop.`, `Coop`, `eG`).
    Coop,
    /// Nordic limited companies (`Oy`, `AB`, `AS`, `ApS`).
    NordicLtd,
}

impl LegalForm {
    /// Short canonical code for reporting and comparison.
    #[must_use]
    pub const fn code(self) -> &'static str {
        match self {
            Self::SL => "SL",
            Self::SA => "SA",
            Self::GmbH => "GMBH",
            Self::AG => "AG",
            Self::KG => "KG",
            Self::BV => "BV",
            Self::NV => "NV",
            Self::VOF => "VOF",
            Self::SARL => "SARL",
            Self::SAS => "SAS",
            Self::SpA => "SPA",
            Self::Srl => "SRL",
            Self::SNC => "SNC",
            Self::Lda => "LDA",
            Self::Ltd => "LTD",
            Self::PLC => "PLC",
            Self::SpZoo => "SPZOO",
            Self::Coop => "COOP",
            Self::NordicLtd => "NORDIC_LTD",
        }
    }
}

impl fmt::Display for LegalForm {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.code())
    }
}

/// Ordered longest-first so multi-token suffixes (e.g. `GMBH CO KG`,
/// `SOCIEDAD DE RESPONSABILIDAD LIMITADA`, `S L U`) match before shorter ones.
const SUFFIX_PATTERNS: &[(&[&str], LegalForm)] = &[
    // 5 token forms
    (
        &[
            "SOCIEDAD",
            "DE",
            "RESPONSABILIDAD",
            "LIMITADA",
            "UNIPERSONAL",
        ],
        LegalForm::SL,
    ),
    // 4 token forms
    (
        &["SOCIEDAD", "DE", "RESPONSABILIDAD", "LIMITADA"],
        LegalForm::SL,
    ),
    (&["GMBH", "UND", "CO", "KG"], LegalForm::GmbH),
    (&["SP", "Z", "O", "O"], LegalForm::SpZoo),
    (&["S", "A", "R", "L"], LegalForm::SARL),
    (&["E", "U", "R", "L"], LegalForm::SARL),
    (&["S", "A", "S", "U"], LegalForm::SAS),
    (&["S", "L", "N", "E"], LegalForm::SL),
    (&["S", "R", "L", "S"], LegalForm::Srl),
    // 3 token forms
    (&["SOCIEDAD", "LIMITADA", "UNIPERSONAL"], LegalForm::SL),
    (&["SOCIEDAD", "ANONIMA", "UNIPERSONAL"], LegalForm::SA),
    (&["SOCIETA", "PER", "AZIONI"], LegalForm::SpA),
    (&["GMBH", "CO", "KG"], LegalForm::GmbH),
    (&["SP", "Z", "OO"], LegalForm::SpZoo),
    (&["S", "L", "U"], LegalForm::SL),
    (&["S", "A", "U"], LegalForm::SA),
    (&["S", "A", "S"], LegalForm::SAS),
    (&["S", "P", "A"], LegalForm::SpA),
    (&["S", "R", "L"], LegalForm::Srl),
    (&["S", "N", "C"], LegalForm::SNC),
    (&["V", "O", "F"], LegalForm::VOF),
    // 2 token forms
    (&["SOCIEDAD", "LIMITADA"], LegalForm::SL),
    (&["SOCIEDAD", "ANONIMA"], LegalForm::SA),
    (&["SOCIEDAD", "COOPERATIVA"], LegalForm::Coop),
    (&["S", "COOP"], LegalForm::Coop),
    (&["CO", "KG"], LegalForm::KG),
    (&["S", "L"], LegalForm::SL),
    (&["S", "A"], LegalForm::SA),
    (&["B", "V"], LegalForm::BV),
    (&["N", "V"], LegalForm::NV),
    (&["S", "C"], LegalForm::Coop),
    (&["E", "G"], LegalForm::Coop),
    (&["A", "S"], LegalForm::NordicLtd),
    // 1 token forms
    (&["SLU"], LegalForm::SL),
    (&["SLNE"], LegalForm::SL),
    (&["SL"], LegalForm::SL),
    (&["SAU"], LegalForm::SA),
    (&["SA"], LegalForm::SA),
    (&["GMBH"], LegalForm::GmbH),
    (&["MBH"], LegalForm::GmbH),
    (&["UG"], LegalForm::GmbH),
    (&["AG"], LegalForm::AG),
    (&["KG"], LegalForm::KG),
    (&["OHG"], LegalForm::KG),
    (&["BV"], LegalForm::BV),
    (&["NV"], LegalForm::NV),
    (&["VOF"], LegalForm::VOF),
    (&["SARL"], LegalForm::SARL),
    (&["EURL"], LegalForm::SARL),
    (&["SASU"], LegalForm::SAS),
    (&["SAS"], LegalForm::SAS),
    (&["SPA"], LegalForm::SpA),
    (&["SRL"], LegalForm::Srl),
    (&["SRLS"], LegalForm::Srl),
    (&["SNC"], LegalForm::SNC),
    (&["LDA"], LegalForm::Lda),
    (&["LIMITADA"], LegalForm::SL),
    (&["LIMITED"], LegalForm::Ltd),
    (&["LTD"], LegalForm::Ltd),
    (&["PLC"], LegalForm::PLC),
    (&["SPZOO"], LegalForm::SpZoo),
    (&["COOP"], LegalForm::Coop),
    (&["SCOOP"], LegalForm::Coop),
    (&["EG"], LegalForm::Coop),
    (&["OY"], LegalForm::NordicLtd),
    (&["AB"], LegalForm::NordicLtd),
    (&["AS"], LegalForm::NordicLtd),
    (&["APS"], LegalForm::NordicLtd),
];

/// Strips a trailing European legal form from `tokens` only when at least one
/// non-legal business token remains before it.
#[must_use]
pub fn strip_trailing_legal_form(tokens: &[String]) -> (&[String], Option<LegalForm>) {
    for &(pattern, form) in SUFFIX_PATTERNS {
        if tokens.len() > pattern.len() {
            let split = tokens.len() - pattern.len();
            let tail = &tokens[split..];
            if tail
                .iter()
                .zip(pattern.iter())
                .all(|(tok, pat)| tok.as_str() == *pat)
            {
                return (&tokens[..split], Some(form));
            }
        }
    }
    (tokens, None)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn toks(s: &str) -> Vec<String> {
        s.split_whitespace().map(str::to_owned).collect()
    }

    #[test]
    fn extracts_spanish_and_european_legal_forms() {
        let cases = [
            ("ACME IBERIA S L", "ACME IBERIA", Some(LegalForm::SL)),
            ("ACME IBERIA SLU", "ACME IBERIA", Some(LegalForm::SL)),
            ("ACME SOCIEDAD LIMITADA", "ACME", Some(LegalForm::SL)),
            (
                "ACME SOCIEDAD DE RESPONSABILIDAD LIMITADA",
                "ACME",
                Some(LegalForm::SL),
            ),
            ("BANCO EJEMPLO S A", "BANCO EJEMPLO", Some(LegalForm::SA)),
            ("MULLER GMBH CO KG", "MULLER", Some(LegalForm::GmbH)),
            ("MULLER GMBH", "MULLER", Some(LegalForm::GmbH)),
            ("ING B V", "ING", Some(LegalForm::BV)),
            ("ACME S A R L", "ACME", Some(LegalForm::SARL)),
            ("FERRARI S P A", "FERRARI", Some(LegalForm::SpA)),
            ("ORLEN SP Z O O", "ORLEN", Some(LegalForm::SpZoo)),
            ("MONDRAGON S COOP", "MONDRAGON", Some(LegalForm::Coop)),
            ("VOLKSBANK EG", "VOLKSBANK", Some(LegalForm::Coop)),
            ("EQUINOR AS", "EQUINOR", Some(LegalForm::NordicLtd)),
            ("NOKIA OY", "NOKIA", Some(LegalForm::NordicLtd)),
        ];
        for (input, want_core, want_form) in cases {
            let t = toks(input);
            let (rest, form) = strip_trailing_legal_form(&t);
            assert_eq!(rest.join(" "), want_core, "input={input}");
            assert_eq!(form, want_form, "input={input}");
        }
    }

    #[test]
    fn suffix_patterns_are_ordered_longest_first() {
        for pair in SUFFIX_PATTERNS.windows(2) {
            assert!(
                pair[0].0.len() >= pair[1].0.len(),
                "{:?} must not precede longer pattern {:?}",
                pair[0].0,
                pair[1].0
            );
        }
    }

    #[test]
    fn does_not_strip_when_only_legal_tokens_present() {
        let t = toks("S L");
        let (rest, form) = strip_trailing_legal_form(&t);
        assert_eq!(rest, &t[..]);
        assert_eq!(form, None);
    }

    #[test]
    fn display_uses_canonical_codes() {
        let forms = [
            (LegalForm::SL, "SL"),
            (LegalForm::SA, "SA"),
            (LegalForm::GmbH, "GMBH"),
            (LegalForm::AG, "AG"),
            (LegalForm::KG, "KG"),
            (LegalForm::BV, "BV"),
            (LegalForm::NV, "NV"),
            (LegalForm::VOF, "VOF"),
            (LegalForm::SARL, "SARL"),
            (LegalForm::SAS, "SAS"),
            (LegalForm::SpA, "SPA"),
            (LegalForm::Srl, "SRL"),
            (LegalForm::SNC, "SNC"),
            (LegalForm::Lda, "LDA"),
            (LegalForm::Ltd, "LTD"),
            (LegalForm::PLC, "PLC"),
            (LegalForm::SpZoo, "SPZOO"),
            (LegalForm::Coop, "COOP"),
            (LegalForm::NordicLtd, "NORDIC_LTD"),
        ];
        for (f, code) in forms {
            assert_eq!(f.to_string(), code);
        }
    }
}
