//! Fast ASCII string similarity metrics and Spanish/European phonetic coding
//! used by the VoP matching engine.

/// Computes Jaro-Winkler similarity in `[0.0, 1.0]` over uppercase ASCII bytes.
#[must_use]
pub fn jaro_winkler(a: &str, b: &str) -> f64 {
    let jaro = jaro(a.as_bytes(), b.as_bytes());
    if jaro < 0.7 {
        return jaro;
    }
    let prefix = a
        .as_bytes()
        .iter()
        .zip(b.as_bytes().iter())
        .take(4)
        .take_while(|(x, y)| x == y)
        .count();
    (jaro + (prefix as f64) * 0.1 * (1.0 - jaro)).min(1.0)
}

fn jaro(a: &[u8], b: &[u8]) -> f64 {
    if a.is_empty() && b.is_empty() {
        return 1.0;
    }
    if a.is_empty() || b.is_empty() {
        return 0.0;
    }
    if a == b {
        return 1.0;
    }

    let max_dist = (a.len().max(b.len()) / 2).saturating_sub(1);
    let mut a_matched = vec![false; a.len()];
    let mut b_matched = vec![false; b.len()];

    let mut matches = 0usize;
    for (i, &ca) in a.iter().enumerate() {
        let start = i.saturating_sub(max_dist);
        let end = (i + max_dist + 1).min(b.len());
        for j in start..end {
            if !b_matched[j] && ca == b[j] {
                a_matched[i] = true;
                b_matched[j] = true;
                matches += 1;
                break;
            }
        }
    }
    if matches == 0 {
        return 0.0;
    }

    let mut transpositions = 0usize;
    let mut k = 0usize;
    for (i, &matched) in a_matched.iter().enumerate() {
        if !matched {
            continue;
        }
        while !b_matched[k] {
            k += 1;
        }
        if a[i] != b[k] {
            transpositions += 1;
        }
        k += 1;
    }

    let m = matches as f64;
    let t = (transpositions as f64) / 2.0;
    (m / (a.len() as f64) + m / (b.len() as f64) + (m - t) / m) / 3.0
}

/// Optimal String Alignment (restricted Damerau-Levenshtein) similarity in
/// `[0.0, 1.0]`, counting adjacent transpositions (`GRACIA` <-> `GARCIA`) as
/// edit distance 1.
#[must_use]
pub fn damerau_levenshtein_sim(a: &str, b: &str) -> f64 {
    let a = a.as_bytes();
    let b = b.as_bytes();
    let max_len = a.len().max(b.len());
    if max_len == 0 {
        return 1.0;
    }
    if a == b {
        return 1.0;
    }
    let dist = osa_distance(a, b);
    1.0 - (dist as f64) / (max_len as f64)
}

fn osa_distance(a: &[u8], b: &[u8]) -> usize {
    // Keep the inner row sized to min(m, n) to bound scratch memory.
    let (a, b) = if a.len() < b.len() { (b, a) } else { (a, b) };
    let m = a.len();
    let n = b.len();
    let mut prev2 = vec![0usize; n + 1];
    let mut prev1: Vec<usize> = (0..=n).collect();
    let mut curr = vec![0usize; n + 1];

    for i in 1..=m {
        curr[0] = i;
        for j in 1..=n {
            let cost = usize::from(a[i - 1] != b[j - 1]);
            let mut best = (prev1[j] + 1).min(curr[j - 1] + 1).min(prev1[j - 1] + cost);
            if i > 1 && j > 1 && a[i - 1] == b[j - 2] && a[i - 2] == b[j - 1] {
                best = best.min(prev2[j - 2] + 1);
            }
            curr[j] = best;
        }
        std::mem::swap(&mut prev2, &mut prev1);
        std::mem::swap(&mut prev1, &mut curr);
    }
    prev1[n]
}

/// Computes a Spanish/European phonetic key over an uppercase ASCII token:
/// - Folds German umlaut digraphs (`AE`→`A`, `OE`→`O`, `UE`→`U`)
/// - Maps Spanish/European homophones: `V`/`W`→`B`, `Z`→`S`, `C`(+`E`/`I`)→`S`,
///   `QU`/`K`/`C`→`K`, `G`(+`E`/`I`)→`J`, `LL`→`Y`, `PH`→`F`, drops silent `H`
/// - Collapses consecutive identical characters.
#[must_use]
pub fn phonetic_key(token: &str) -> String {
    let bytes = token.as_bytes();
    let mut out = String::with_capacity(bytes.len());
    let mut i = 0;

    let push_dedup = |buf: &mut String, ch: char| {
        if !buf.ends_with(ch) {
            buf.push(ch);
        }
    };

    while i < bytes.len() {
        let next = bytes.get(i + 1).copied();
        match (bytes[i], next) {
            // Silent H (except CH -> X).
            (b'C', Some(b'H')) => {
                push_dedup(&mut out, 'X');
                i += 2;
            }
            (b'P', Some(b'H')) => {
                push_dedup(&mut out, 'F');
                i += 2;
            }
            (b'Q', Some(b'U')) => {
                push_dedup(&mut out, 'K');
                i += 2;
            }
            (b'L', Some(b'L')) => {
                push_dedup(&mut out, 'Y');
                i += 2;
            }
            // German transliterated umlauts (MUELLER == MULLER, SCHROEDER == SCHRODER).
            (b'A', Some(b'E')) => {
                push_dedup(&mut out, 'A');
                i += 2;
            }
            (b'O', Some(b'E')) => {
                push_dedup(&mut out, 'O');
                i += 2;
            }
            (b'U', Some(b'E')) => {
                push_dedup(&mut out, 'U');
                i += 2;
            }
            (b'H', _) => {
                i += 1;
            }
            (b'V' | b'W', _) => {
                push_dedup(&mut out, 'B');
                i += 1;
            }
            (b'Z', _) => {
                push_dedup(&mut out, 'S');
                i += 1;
            }
            (b'C', Some(b'E' | b'I')) => {
                push_dedup(&mut out, 'S');
                i += 1;
            }
            (b'C' | b'Q', _) => {
                push_dedup(&mut out, 'K');
                i += 1;
            }
            (b'G', Some(b'E' | b'I')) => {
                push_dedup(&mut out, 'J');
                i += 1;
            }
            (c, _) => {
                push_dedup(&mut out, char::from(c));
                i += 1;
            }
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn jaro_winkler_handles_edges_and_transpositions() {
        assert!((jaro_winkler("", "") - 1.0).abs() < 1e-9);
        assert!((jaro_winkler("ABC", "") - 0.0).abs() < 1e-9);
        assert!((jaro_winkler("GARCIA", "GARCIA") - 1.0).abs() < 1e-9);
        assert!((jaro_winkler("ABCD", "WXYZ") - 0.0).abs() < 1e-9);
        assert!(jaro_winkler("GARCIA", "GRACIA") > 0.90);
        assert!(jaro_winkler("MARTHA", "MARHTA") > 0.96);
    }

    #[test]
    fn damerau_levenshtein_treats_adjacent_transposition_as_one_edit() {
        assert!((damerau_levenshtein_sim("", "") - 1.0).abs() < 1e-9);
        assert!((damerau_levenshtein_sim("GARCIA", "GARCIA") - 1.0).abs() < 1e-9);
        // 6 chars, 1 transposition -> 5/6 = 0.8333...
        let sim = damerau_levenshtein_sim("GARCIA", "GRACIA");
        assert!((sim - (5.0 / 6.0)).abs() < 1e-9, "sim={sim}");
    }

    #[test]
    fn phonetic_key_matches_spanish_and_german_equivalents() {
        assert_eq!(phonetic_key("VAZQUEZ"), phonetic_key("BASQUES"));
        assert_eq!(phonetic_key("JIMENEZ"), phonetic_key("GIMENES"));
        assert_eq!(phonetic_key("HERNANDEZ"), phonetic_key("ERNANDES"));
        assert_eq!(phonetic_key("CASTILLO"), phonetic_key("KASTIYO"));
        assert_eq!(phonetic_key("MUELLER"), phonetic_key("MULLER"));
        assert_eq!(phonetic_key("SCHROEDER"), phonetic_key("SCHRODER"));
        assert_eq!(phonetic_key("STEPHAN"), phonetic_key("STEFAN"));
        assert_eq!(phonetic_key("CESAR"), phonetic_key("SESAR"));
        assert_eq!(phonetic_key("BAECKER"), phonetic_key("BACKER"));
        assert_eq!(phonetic_key("SANCHEZ"), phonetic_key("SANXES"));
    }
}
