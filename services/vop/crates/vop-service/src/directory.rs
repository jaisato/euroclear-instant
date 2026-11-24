//! Simulated European PSP payee directory and ISO 13616 IBAN validation.
//!
//! Includes realistic Spanish and European accounts (individuals, legal
//! entities with trading names, closed accounts) plus deterministic fault
//! injection endpoints so circuit-breaker degradation (`NOAP`) can be exercised
//! locally and in integration tests.

use std::{collections::HashMap, future::Future, pin::Pin, time::Duration};
use vop_core::{AccountHolderRecord, PartyType};

/// BIC reserved for simulating an unreachable responding PSP.
pub const FAULT_UNAVAILABLE_BIC: &str = "FAILDEFFXXX";
/// IBAN mapped to an unreachable responding PSP.
pub const FAULT_UNAVAILABLE_IBAN: &str = "DE44500105175407324931";
/// BIC reserved for simulating a slow responding PSP that breaches timeout.
pub const FAULT_SLOW_BIC: &str = "SLOWFRPPXXX";

/// Validation errors for IBAN and BIC identifiers.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum IdentifierError {
    /// The IBAN failed ISO 13616 structure or ISO 7064 mod-97 validation.
    #[error("invalid IBAN: {0}")]
    InvalidIban(&'static str),
    /// The BIC failed ISO 9362 8- or 11-character format validation.
    #[error("invalid BIC: expected 8 or 11 alphanumeric ISO 9362 characters")]
    InvalidBic,
}

/// Normalises and validates an IBAN against ISO 13616 length, check-digit
/// bounds (`02..=98`), character set and ISO 7064 Mod-97-10 checksum.
pub fn normalize_and_validate_iban(raw: &str) -> Result<String, IdentifierError> {
    let iban: String = raw
        .chars()
        .filter(|c| !c.is_whitespace())
        .map(|c| c.to_ascii_uppercase())
        .collect();

    if iban.len() < 15 || iban.len() > 34 {
        return Err(IdentifierError::InvalidIban(
            "length must be between 15 and 34 characters",
        ));
    }

    let bytes = iban.as_bytes();
    if !bytes[0].is_ascii_uppercase() || !bytes[1].is_ascii_uppercase() {
        return Err(IdentifierError::InvalidIban("country code must be A-Z"));
    }
    if let Some(expected) = sepa_iban_length(&iban[..2])
        && iban.len() != expected
    {
        return Err(IdentifierError::InvalidIban(
            "length does not match SEPA country specification",
        ));
    }
    if !bytes[2].is_ascii_digit() || !bytes[3].is_ascii_digit() {
        return Err(IdentifierError::InvalidIban("check digits must be numeric"));
    }
    if matches!(&iban[2..4], "00" | "01" | "99") {
        return Err(IdentifierError::InvalidIban(
            "check digits 00, 01 and 99 are forbidden by ISO 13616",
        ));
    }

    let mut rem: u32 = 0;
    for &b in bytes[4..].iter().chain(&bytes[..4]) {
        match b {
            b'0'..=b'9' => rem = (rem * 10 + u32::from(b - b'0')) % 97,
            b'A'..=b'Z' => rem = (rem * 100 + u32::from(b - b'A') + 10) % 97,
            _ => {
                return Err(IdentifierError::InvalidIban(
                    "IBAN must contain only ASCII letters and digits",
                ));
            }
        }
    }
    if rem != 1 {
        return Err(IdentifierError::InvalidIban("mod-97 checksum failed"));
    }

    Ok(iban)
}

/// Normalises and validates an ISO 9362 8- or 11-character BIC.
pub fn normalize_and_validate_bic(raw: &str) -> Result<String, IdentifierError> {
    let bic = raw.trim().to_ascii_uppercase();
    let bytes = bic.as_bytes();
    let valid_len = bytes.len() == 8 || bytes.len() == 11;
    if !valid_len {
        return Err(IdentifierError::InvalidBic);
    }
    let bank_ok = bytes[0..4].iter().all(u8::is_ascii_uppercase);
    let country_ok = bytes[4..6].iter().all(u8::is_ascii_uppercase);
    let rest_ok = bytes[6..].iter().all(u8::is_ascii_alphanumeric);
    if !(bank_ok && country_ok && rest_ok) {
        return Err(IdentifierError::InvalidBic);
    }
    Ok(bic)
}

const fn sepa_iban_length(country: &str) -> Option<usize> {
    match country.as_bytes() {
        b"AD" | b"CZ" | b"ES" | b"RO" | b"SE" => Some(24),
        b"AT" | b"EE" | b"LT" | b"LU" => Some(20),
        b"BE" => Some(16),
        b"BG" | b"DE" | b"GB" | b"IE" | b"VA" => Some(22),
        b"CH" | b"HR" | b"LI" | b"LV" => Some(21),
        b"CY" | b"HU" | b"PL" => Some(28),
        b"DK" | b"FI" | b"NL" => Some(18),
        b"FR" | b"GR" | b"IT" | b"MC" | b"SM" => Some(27),
        b"GI" => Some(23),
        b"IS" => Some(26),
        b"MT" => Some(31),
        b"NO" => Some(15),
        b"PT" => Some(25),
        b"SI" => Some(19),
        b"SK" => Some(24),
        _ => None,
    }
}

/// Account record returned by a responding PSP.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DirectoryEntry {
    /// Canonical uppercase IBAN.
    pub iban: String,
    /// Responding PSP BIC.
    pub bic: String,
    /// Account holder identity used for VoP name matching.
    pub holder: AccountHolderRecord,
    /// Whether the account is open and able to receive instant transfers.
    pub active: bool,
}

/// Outcome of querying a responding PSP directory.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum DirectoryError {
    /// The responding PSP confirmed the IBAN does not exist (EPC `AC01`).
    #[error("account not found at responding PSP")]
    AccountNotFound,
    /// The responding PSP confirmed the account is closed (EPC `AC04`).
    #[error("account is closed at responding PSP")]
    AccountClosed,
    /// The responding PSP failed or was unreachable (trips circuit breaker).
    #[error("responding PSP unavailable: {0}")]
    PspUnavailable(String),
}

impl DirectoryError {
    /// Returns `true` when this error reflects downstream PSP unavailability
    /// rather than a clean domain answer from the PSP.
    #[must_use]
    pub const fn trips_circuit(&self) -> bool {
        matches!(self, Self::PspUnavailable(_))
    }
}

/// Boxed future returned by [`PayeeDirectory::lookup`].
pub type LookupFuture<'a> =
    Pin<Box<dyn Future<Output = Result<DirectoryEntry, DirectoryError>> + Send + 'a>>;

/// Abstraction over a responding-PSP account directory.
pub trait PayeeDirectory: Send + Sync {
    /// Resolves `canonical_iban` (and optional `canonical_bic`) at the
    /// responding PSP.
    fn lookup<'a>(
        &'a self,
        canonical_iban: &'a str,
        canonical_bic: Option<&'a str>,
    ) -> LookupFuture<'a>;
}

/// Deterministic in-memory European PSP directory with fault-injection rules.
#[derive(Debug, Clone)]
pub struct SimulatedDirectory {
    entries: HashMap<String, DirectoryEntry>,
    slow_delay: Duration,
}

impl Default for SimulatedDirectory {
    fn default() -> Self {
        Self::seeded(Duration::from_secs(2))
    }
}

impl SimulatedDirectory {
    /// Creates a directory pre-populated with realistic Spanish and European
    /// accounts and fault-injection rules (`FAILDEFFXXX`, `SLOWFRPPXXX`).
    #[must_use]
    pub fn seeded(slow_delay: Duration) -> Self {
        let records = [
            DirectoryEntry {
                iban: "ES7921000813610123456789".into(),
                bic: "CAIXESBBXXX".into(),
                holder: AccountHolderRecord {
                    legal_name: "María García López".into(),
                    party_type: PartyType::NaturalPerson,
                    trading_names: vec![],
                },
                active: true,
            },
            DirectoryEntry {
                iban: "ES9121000418450200051332".into(),
                bic: "CAIXESBBXXX".into(),
                holder: AccountHolderRecord {
                    legal_name: "Industria de Diseño Textil, S.A.".into(),
                    party_type: PartyType::LegalEntity,
                    trading_names: vec!["Inditex".into(), "Zara".into()],
                },
                active: true,
            },
            DirectoryEntry {
                iban: "ES6621000418401234567891".into(),
                bic: "CAIXESBBXXX".into(),
                holder: AccountHolderRecord {
                    legal_name: "Carlos Ruiz Moreno".into(),
                    party_type: PartyType::NaturalPerson,
                    trading_names: vec![],
                },
                active: false,
            },
            DirectoryEntry {
                iban: "DE89370400440532013000".into(),
                bic: "COBADEFFXXX".into(),
                holder: AccountHolderRecord {
                    legal_name: "Jürgen Müller".into(),
                    party_type: PartyType::NaturalPerson,
                    trading_names: vec![],
                },
                active: true,
            },
            DirectoryEntry {
                iban: "FR7630006000011234567890189".into(),
                bic: "BNPAFRPPXXX".into(),
                holder: AccountHolderRecord {
                    legal_name: "Société Générale Tech S.A.S.".into(),
                    party_type: PartyType::LegalEntity,
                    trading_names: vec!["SG Tech".into()],
                },
                active: true,
            },
            DirectoryEntry {
                iban: "NL91ABNA0417164300".into(),
                bic: "ABNANL2AXXX".into(),
                holder: AccountHolderRecord {
                    legal_name: "Bram van den Berg".into(),
                    party_type: PartyType::NaturalPerson,
                    trading_names: vec![],
                },
                active: true,
            },
            DirectoryEntry {
                iban: "IT60X0542811101000000123456".into(),
                bic: "BCITITMMXXX".into(),
                holder: AccountHolderRecord {
                    legal_name: "Ferrero Industriale S.p.A.".into(),
                    party_type: PartyType::LegalEntity,
                    trading_names: vec!["Ferrero".into()],
                },
                active: true,
            },
        ];

        let entries = records
            .into_iter()
            .map(|entry| (entry.iban.clone(), entry))
            .collect();
        Self {
            entries,
            slow_delay,
        }
    }

    /// Inserts or replaces an account entry (useful in tests and fixtures).
    pub fn insert(&mut self, entry: DirectoryEntry) {
        self.entries.insert(entry.iban.clone(), entry);
    }
}

impl PayeeDirectory for SimulatedDirectory {
    fn lookup<'a>(
        &'a self,
        canonical_iban: &'a str,
        canonical_bic: Option<&'a str>,
    ) -> LookupFuture<'a> {
        let iban = canonical_iban.to_owned();
        let bic = canonical_bic.map(ToOwned::to_owned);
        let entry = self.entries.get(canonical_iban).cloned();
        let slow_delay = self.slow_delay;

        Box::pin(async move {
            let fault_unavail_iban = iban == FAULT_UNAVAILABLE_IBAN
                && (bic.is_none() || bic.as_deref() == Some(FAULT_UNAVAILABLE_BIC));
            if bic.as_deref() == Some(FAULT_UNAVAILABLE_BIC) || fault_unavail_iban {
                return Err(DirectoryError::PspUnavailable(
                    "simulated responding PSP 503".into(),
                ));
            }
            if bic.as_deref() == Some(FAULT_SLOW_BIC) {
                tokio::time::sleep(slow_delay).await;
                return Err(DirectoryError::PspUnavailable(
                    "simulated responding PSP timeout".into(),
                ));
            }
            match entry {
                Some(e) if !e.active => Err(DirectoryError::AccountClosed),
                Some(e) => Ok(e),
                None => Err(DirectoryError::AccountNotFound),
            }
        })
    }
}

/// Computes the PSP routing key used to isolate circuit breakers per bank.
///
/// - When an explicit BIC is present, normalises 8-character BICs to 11
///   characters (`+ "XXX"`) so head-office aliases share a single breaker.
/// - Otherwise derives `country + bank_code` by stripping the per-account
///   Mod-97 check digits (`iban[2..4]`), so accounts at the same bank share a
///   single circuit breaker regardless of individual check digits.
#[must_use]
pub fn psp_routing_key(canonical_iban: &str, canonical_bic: Option<&str>) -> String {
    if let Some(bic) = canonical_bic {
        return if bic.len() == 8 {
            format!("{bic}XXX")
        } else {
            bic.to_owned()
        };
    }
    if canonical_iban.len() >= 8 {
        return format!("{}{}", &canonical_iban[0..2], &canonical_iban[4..8]);
    }
    canonical_iban.to_owned()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn validates_sepa_ibans_and_rejects_malformed_ones() {
        for raw in [
            "es79 2100 0813 6101 2345 6789",
            "DE89370400440532013000",
            "FR7630006000011234567890189",
            "NL91ABNA0417164300",
            "IT60X0542811101000000123456",
            "PT50000201231234567890154",
            "BE68539007547034",
            "AT611904300234573201",
            "CH9300762011623852957",
            "CY17002001280000001200527600",
            "GI75NWBK000000007099453",
            "IS140159260076545510730339",
            "MT84MALT011000012345MTLCAST001S",
            "NO9386011117947",
            "SI56191000000123438",
            "SK3112000000198742637541",
            // Non-SEPA valid IBAN (Brazil, 29 chars) passes generic ISO 7064 check.
            "BR1800000000141455123924100C2",
        ] {
            let norm = normalize_and_validate_iban(raw).unwrap_or_else(|e| panic!("{raw}: {e}"));
            assert!(!norm.contains(' '));
        }

        for bad in [
            "SHORT",
            "127921000813610123456789",
            "ES792100081361012345678",  // ES wrong length (23)
            "ESXX21000813610123456789", // non-numeric check
            "ES0021000813610123456789", // forbidden check 00
            "ES0121000813610123456789", // forbidden check 01
            "ES9921000813610123456789", // forbidden check 99
            "ES792100081361012345678!", // illegal char
            "ES7921000813610123456788", // bad mod-97 checksum
        ] {
            assert!(
                normalize_and_validate_iban(bad).is_err(),
                "{bad} must fail IBAN validation"
            );
        }
    }

    #[test]
    fn validates_bic_codes() {
        assert_eq!(
            normalize_and_validate_bic(" caixesbbxxx "),
            Ok("CAIXESBBXXX".into())
        );
        assert_eq!(
            normalize_and_validate_bic("COBADEFF"),
            Ok("COBADEFF".into())
        );
        for bad in ["SHORT", "1234ESBBXXX", "CAIX12BBXXX", "CAIXESBB!!1"] {
            assert_eq!(
                normalize_and_validate_bic(bad),
                Err(IdentifierError::InvalidBic),
                "{bad}"
            );
        }
    }

    #[tokio::test]
    async fn simulated_directory_serves_entries_closed_missing_and_faults() {
        let mut dir = SimulatedDirectory::seeded(Duration::from_millis(10));
        assert!(dir.lookup("ES7921000813610123456789", None).await.is_ok());

        let closed = dir
            .lookup("ES6621000418401234567891", None)
            .await
            .expect_err("closed");
        assert_eq!(closed, DirectoryError::AccountClosed);
        assert!(!closed.trips_circuit());

        let missing = dir
            .lookup("PT50000201231234567890154", None)
            .await
            .expect_err("missing");
        assert_eq!(missing, DirectoryError::AccountNotFound);
        assert!(!missing.trips_circuit());

        let down = dir
            .lookup(FAULT_UNAVAILABLE_IBAN, None)
            .await
            .expect_err("fault");
        assert!(down.trips_circuit());

        let slow = dir
            .lookup("ES7921000813610123456789", Some(FAULT_SLOW_BIC))
            .await
            .expect_err("slow");
        assert!(slow.trips_circuit());

        dir.insert(DirectoryEntry {
            iban: "PT50000201231234567890154".into(),
            bic: "CGDIPTPLXXX".into(),
            holder: AccountHolderRecord {
                legal_name: "João Silva".into(),
                party_type: PartyType::NaturalPerson,
                trading_names: vec![],
            },
            active: true,
        });
        assert!(dir.lookup("PT50000201231234567890154", None).await.is_ok());

        // Foreign BIC with FAULT_UNAVAILABLE_IBAN must NOT fault/poison another bank.
        assert_eq!(
            dir.lookup(FAULT_UNAVAILABLE_IBAN, Some("COBADEFFXXX"))
                .await
                .expect_err("not found"),
            DirectoryError::AccountNotFound
        );

        assert_eq!(
            psp_routing_key("ES7921000813610123456789", Some("CAIXESBBXXX")),
            "CAIXESBBXXX"
        );
        assert_eq!(
            psp_routing_key("ES7921000813610123456789", Some("CAIXESBB")),
            "CAIXESBBXXX"
        );
        // Accounts at the same bank (2100) share routing key "ES2100" despite different check digits.
        assert_eq!(psp_routing_key("ES7921000813610123456789", None), "ES2100");
        assert_eq!(psp_routing_key("ES9121000418450200051332", None), "ES2100");
        assert_eq!(psp_routing_key("SHORT", None), "SHORT");
    }
}
