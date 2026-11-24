//! Streaming parser for the EU Consolidated Financial Sanctions XML feed
//! (European Commission FSF export schema).
//!
//! Explicitly rejects XML `<!DOCTYPE>` declarations to prevent XXE and entity
//! expansion attacks, and enforces bounded size, entity, and alias counts.

use quick_xml::{
    Reader, XmlVersion,
    events::{BytesStart, Event},
};
use std::collections::HashSet;
use vop_core::PartyType;

/// Maximum input XML size accepted by [`parse_eu_sanctions_xml`] (32 MiB).
pub const MAX_XML_BYTES: usize = 32 * 1024 * 1024;
/// Maximum number of `<sanctionEntity>` entries accepted from one feed.
const MAX_ENTITIES: usize = 200_000;
/// Maximum number of `<nameAlias>` entries accepted per entity.
pub const MAX_ALIASES_PER_ENTITY: usize = 256;
/// Maximum total `<nameAlias>` entries accepted across an entire feed.
const MAX_TOTAL_ALIASES: usize = 500_000;

/// Parsed EU Consolidated Financial Sanctions export.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SanctionsList {
    /// Optional `generationDate` attribute from the root `<export>` element.
    pub generation_date: Option<String>,
    /// Parsed sanctioned persons and enterprises with at least one valid alias.
    pub entries: Vec<SanctionEntry>,
}

/// Single `<sanctionEntity>` entry from the EU sanctions list.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SanctionEntry {
    /// EU logical identifier (`logicalId`).
    pub logical_id: String,
    /// Official EU reference number (`euReferenceNumber`, falls back to `logical_id`).
    pub eu_reference: String,
    /// Natural person (`person`) or legal entity (`enterprise`).
    pub party_type: PartyType,
    /// Deduplicated non-empty `wholeName` aliases associated with this entity.
    pub names: Vec<String>,
}

/// Errors produced when parsing an EU sanctions XML feed.
#[derive(Debug, thiserror::Error)]
pub enum ParseError {
    /// Input exceeds [`MAX_XML_BYTES`].
    #[error("sanctions XML exceeds {MAX_XML_BYTES} byte limit")]
    InputTooLarge,
    /// Input contains a forbidden `<!DOCTYPE>` declaration.
    #[error("DOCTYPE / DTD declarations are forbidden in sanctions XML")]
    DocTypeForbidden,
    /// Too many `<sanctionEntity>` elements in a single file.
    #[error("sanctions XML exceeds {MAX_ENTITIES} entity limit")]
    TooManyEntities,
    /// Too many `<nameAlias>` elements in one entity or across the feed.
    #[error("sanctions XML exceeds alias limit")]
    TooManyAliases,
    /// Underlying XML syntax or UTF-8 decoding error.
    #[error("invalid sanctions XML: {0}")]
    Xml(String),
    /// Feed did not contain any parseable `<sanctionEntity>` entries.
    #[error("sanctions XML contained zero valid entries")]
    EmptyFeed,
}

/// Parses an EU Consolidated Financial Sanctions XML document into a
/// [`SanctionsList`].
pub fn parse_eu_sanctions_xml(xml: &[u8]) -> Result<SanctionsList, ParseError> {
    if xml.len() > MAX_XML_BYTES {
        return Err(ParseError::InputTooLarge);
    }

    let mut reader = Reader::from_reader(xml);
    reader.config_mut().trim_text(true);

    let mut buf = Vec::with_capacity(4096);
    let mut generation_date: Option<String> = None;
    let mut entries: Vec<SanctionEntry> = Vec::new();
    let mut current: Option<PendingEntity> = None;
    let mut total_aliases: usize = 0;

    loop {
        buf.clear();
        match reader.read_event_into(&mut buf) {
            Ok(Event::DocType(_)) => return Err(ParseError::DocTypeForbidden),
            Ok(Event::Start(ref e)) => {
                handle_open_tag(
                    e,
                    &mut generation_date,
                    &mut current,
                    entries.len(),
                    &mut total_aliases,
                )?;
            }
            Ok(Event::Empty(ref e)) => {
                handle_open_tag(
                    e,
                    &mut generation_date,
                    &mut current,
                    entries.len(),
                    &mut total_aliases,
                )?;
                if local_name(e.name().as_ref()) == "sanctionEntity"
                    && let Some(entity) = current.take().and_then(PendingEntity::finish)
                {
                    entries.push(entity);
                }
            }
            Ok(Event::End(ref e)) => {
                if local_name(e.name().as_ref()) == "sanctionEntity"
                    && let Some(entity) = current.take().and_then(PendingEntity::finish)
                {
                    entries.push(entity);
                }
            }
            Ok(Event::Eof) => break,
            Ok(_) => {}
            Err(err) => return Err(ParseError::Xml(err.to_string())),
        }
    }

    if entries.is_empty() {
        return Err(ParseError::EmptyFeed);
    }

    Ok(SanctionsList {
        generation_date,
        entries,
    })
}

struct PendingEntity {
    logical_id: String,
    eu_reference: String,
    party_type: PartyType,
    seen_names: HashSet<String>,
    names: Vec<String>,
}

impl PendingEntity {
    fn finish(self) -> Option<SanctionEntry> {
        if self.names.is_empty() {
            return None;
        }
        let eu_reference = if self.eu_reference.is_empty() {
            self.logical_id.clone()
        } else {
            self.eu_reference
        };
        Some(SanctionEntry {
            logical_id: self.logical_id,
            eu_reference,
            party_type: self.party_type,
            names: self.names,
        })
    }
}

fn handle_open_tag(
    e: &BytesStart<'_>,
    generation_date: &mut Option<String>,
    current: &mut Option<PendingEntity>,
    existing_count: usize,
    total_aliases: &mut usize,
) -> Result<(), ParseError> {
    match local_name(e.name().as_ref()) {
        "export" => {
            if let Some(date) = attr_value(e, "generationDate")? {
                *generation_date = Some(date);
            }
        }
        "sanctionEntity" => {
            if existing_count >= MAX_ENTITIES {
                return Err(ParseError::TooManyEntities);
            }
            let logical_id = attr_value(e, "logicalId")?.unwrap_or_default();
            let eu_reference = attr_value(e, "euReferenceNumber")?.unwrap_or_default();
            *current = Some(PendingEntity {
                logical_id,
                eu_reference,
                party_type: PartyType::NaturalPerson,
                seen_names: HashSet::new(),
                names: Vec::new(),
            });
        }
        "subjectType" => {
            if let Some(entity) = current.as_mut()
                && let Some(code) = attr_value(e, "code")?
            {
                entity.party_type = if code.eq_ignore_ascii_case("enterprise")
                    || code.eq_ignore_ascii_case("entity")
                {
                    PartyType::LegalEntity
                } else {
                    PartyType::NaturalPerson
                };
            }
        }
        "nameAlias" => {
            if let Some(entity) = current.as_mut()
                && let Some(whole_name) = attr_value(e, "wholeName")?
            {
                let trimmed = whole_name.trim();
                if !trimmed.is_empty() && entity.seen_names.insert(trimmed.to_owned()) {
                    if entity.names.len() >= MAX_ALIASES_PER_ENTITY
                        || *total_aliases >= MAX_TOTAL_ALIASES
                    {
                        return Err(ParseError::TooManyAliases);
                    }
                    *total_aliases += 1;
                    entity.names.push(trimmed.to_owned());
                }
            }
        }
        _ => {}
    }
    Ok(())
}

fn attr_value(e: &BytesStart<'_>, key: &str) -> Result<Option<String>, ParseError> {
    for attr in e.attributes() {
        let attr = attr.map_err(|err| ParseError::Xml(err.to_string()))?;
        if local_name(attr.key.as_ref()) == key {
            let val = attr
                .normalized_value(XmlVersion::default())
                .map_err(|err| ParseError::Xml(err.to_string()))?;
            return Ok(Some(val.into_owned()));
        }
    }
    Ok(None)
}

fn local_name(raw: &str) -> &str {
    match raw.rsplit_once(':') {
        Some((_, local)) => local,
        None => raw,
    }
}

/// Embedded offline EU sanctions XML fixture for CI and local testing.
pub const SAMPLE_EU_SANCTIONS_XML: &[u8] = include_bytes!("../fixtures/eu-sanctions-sample.xml");

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_sample_eu_sanctions_fixture() {
        let list = parse_eu_sanctions_xml(SAMPLE_EU_SANCTIONS_XML).expect("valid fixture");
        assert_eq!(
            list.generation_date.as_deref(),
            Some("2026-11-24T06:00:00.000+01:00")
        );
        assert_eq!(list.entries.len(), 6);

        let first = &list.entries[0];
        assert_eq!(first.logical_id, "900001");
        assert_eq!(first.eu_reference, "EU.9001.01");
        assert_eq!(first.party_type, PartyType::NaturalPerson);
        assert_eq!(first.names.len(), 3);

        let corp = &list.entries[3];
        assert_eq!(corp.party_type, PartyType::LegalEntity);
        assert_eq!(
            corp.names,
            vec!["Meridian Maritime Holdings S.A.", "Meridian Maritime"]
        );
    }

    #[test]
    fn deduplicates_aliases_and_skips_nameless_entities() {
        let xml = br#"
        <fsd:export xmlns:fsd="http://eu.europa.ec/fpi/fsd/export">
            <fsd:sanctionEntity logicalId="10">
                <fsd:subjectType code="entity"/>
                <fsd:nameAlias wholeName="  Alpha Corp  "/>
                <fsd:nameAlias wholeName="Alpha Corp"/>
                <fsd:nameAlias wholeName="   "/>
            </fsd:sanctionEntity>
            <fsd:sanctionEntity logicalId="11"/>
        </fsd:export>"#;
        let list = parse_eu_sanctions_xml(xml).expect("parse");
        assert_eq!(list.entries.len(), 1);
        assert_eq!(list.entries[0].eu_reference, "10");
        assert_eq!(list.entries[0].party_type, PartyType::LegalEntity);
        assert_eq!(list.entries[0].names, vec!["Alpha Corp"]);
    }

    #[test]
    fn rejects_doctype_malformed_empty_oversized_and_excessive_aliases() {
        let xxe = br#"<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY x "a">]><export/>"#;
        assert!(matches!(
            parse_eu_sanctions_xml(xxe),
            Err(ParseError::DocTypeForbidden)
        ));

        assert!(matches!(
            parse_eu_sanctions_xml(b"<export></export>"),
            Err(ParseError::EmptyFeed)
        ));

        assert!(matches!(
            parse_eu_sanctions_xml(b"<export><sanctionEntity attr=\"unclosed></export>"),
            Err(ParseError::Xml(_))
        ));

        let huge = vec![b' '; MAX_XML_BYTES + 1];
        assert!(matches!(
            parse_eu_sanctions_xml(&huge),
            Err(ParseError::InputTooLarge)
        ));

        // Exceeding MAX_ALIASES_PER_ENTITY is rejected cleanly.
        let mut many = String::from("<export><sanctionEntity logicalId=\"1\">");
        for i in 0..=MAX_ALIASES_PER_ENTITY {
            use std::fmt::Write as _;
            let _ = write!(many, "<nameAlias wholeName=\"Alias {i}\"/>");
        }
        many.push_str("</sanctionEntity></export>");
        assert!(matches!(
            parse_eu_sanctions_xml(many.as_bytes()),
            Err(ParseError::TooManyAliases)
        ));
    }
}
