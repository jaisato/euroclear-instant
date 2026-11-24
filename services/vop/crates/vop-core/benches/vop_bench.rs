//! Criterion benchmark for the VoP v2.0 matching engine (target: p99 < 5 ms).
#![allow(missing_docs)]

use criterion::{Criterion, criterion_group, criterion_main};
use std::hint::black_box;
use vop_core::{AccountHolderRecord, MatchingRules, PartyType, match_payee};

fn bench_vop_matching(c: &mut Criterion) {
    let rules = MatchingRules::embedded_default();
    let person = AccountHolderRecord {
        legal_name: "José María Núñez de la Cruz".into(),
        party_type: PartyType::NaturalPerson,
        trading_names: vec![],
    };
    let company = AccountHolderRecord {
        legal_name: "Industria de Diseño Textil, S.A.".into(),
        party_type: PartyType::LegalEntity,
        trading_names: vec!["Inditex".into(), "Zara".into()],
    };

    c.bench_function("vop_natural_person_close_match", |b| {
        b.iter(|| {
            black_box(match_payee(
                black_box("Jose Maria Nunez Cruz"),
                black_box(&person),
                &rules,
            ))
        });
    });

    c.bench_function("vop_legal_entity_trading_name", |b| {
        b.iter(|| {
            black_box(match_payee(
                black_box("Inditex SA"),
                black_box(&company),
                &rules,
            ))
        });
    });
}

criterion_group!(benches, bench_vop_matching);
criterion_main!(benches);
