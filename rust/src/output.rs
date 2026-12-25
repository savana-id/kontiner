//! Rendering that matches the Go CLI byte for byte.

use chrono::DateTime;
use serde_json::{Map, Value};
use std::time::{SystemTime, UNIX_EPOCH};

/// Indented JSON with a final newline. Go escapes <, >, & and the two
/// Unicode line separators; they can only occur inside strings.
pub fn json(v: &Value) -> String {
    let mut s = serde_json::to_string_pretty(v).expect("a JSON value serializes");
    for (c, esc) in [
        ('<', "\\u003c"),
        ('>', "\\u003e"),
        ('&', "\\u0026"),
        ('\u{2028}', "\\u2028"),
        ('\u{2029}', "\\u2029"),
    ] {
        if s.contains(c) {
            s = s.replace(c, esc);
        }
    }
    s.push('\n');
    s
}

/// Sorts object keys at every level, as Go prints a decoded map.
pub fn sorted(v: Value) -> Value {
    match v {
        Value::Object(m) => {
            let mut entries: Vec<_> = m.into_iter().collect();
            entries.sort_by(|a, b| a.0.cmp(&b.0));
            Value::Object(
                entries
                    .into_iter()
                    .map(|(k, v)| (k, sorted(v)))
                    .collect::<Map<_, _>>(),
            )
        }
        Value::Array(l) => Value::Array(l.into_iter().map(sorted).collect()),
        v => v,
    }
}

/// Columns two spaces apart; the last cell of a row is not padded.
pub fn table(rows: &[Vec<String>]) -> String {
    let cols = rows.iter().map(Vec::len).max().unwrap_or(0);
    let widths: Vec<usize> = (0..cols)
        .map(|c| {
            rows.iter()
                .filter_map(|r| r.get(c))
                .map(|s| s.chars().count())
                .max()
                .unwrap_or(0)
                + 2
        })
        .collect();
    let mut out = String::new();
    for row in rows {
        for (c, cell) in row.iter().enumerate() {
            out.push_str(cell);
            if c + 1 < row.len() {
                out.extend(std::iter::repeat_n(' ', widths[c] - cell.chars().count()));
            }
        }
        out.push('\n');
    }
    out
}

pub fn now_ms() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_millis() as i64)
}

/// Milliseconds since 1970 of an RFC 3339 time; None if unset or invalid.
pub fn parse_ms(s: &str) -> Option<i64> {
    let t = DateTime::parse_from_rfc3339(s).ok()?.timestamp_millis();
    (t != -62_135_596_800_000).then_some(t) // Go's zero time, year 1
}

/// The largest unit only: 12s, 5m, 47h, 3d.
pub fn short_duration(ms: i64) -> String {
    let s = ms / 1000;
    match s {
        _ if s < 60 => format!("{s}s"),
        _ if s < 3600 => format!("{}m", s / 60),
        _ if s < 48 * 3600 => format!("{}h", s / 3600),
        _ => format!("{}d", s / 86400),
    }
}

/// Whole seconds as Go prints a Duration: 203h44m52s.
pub fn go_duration(secs: i64) -> String {
    let (sign, s) = (if secs < 0 { "-" } else { "" }, secs.unsigned_abs());
    match s {
        0..=59 => format!("{sign}{s}s"),
        60..=3599 => format!("{sign}{}m{}s", s / 60, s % 60),
        _ => format!("{sign}{}h{}m{}s", s / 3600, s / 60 % 60, s % 60),
    }
}

/// At most n bytes, ending in "…" when cut.
pub fn truncate(s: &str, n: usize) -> String {
    if s.len() <= n {
        return s.into();
    }
    let mut end = n - 1;
    while !s.is_char_boundary(end) {
        end -= 1;
    }
    format!("{}…", &s[..end])
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn durations() {
        for (s, want) in [(0, "0s"), (60, "1m0s"), (733492, "203h44m52s"), (-5, "-5s")] {
            assert_eq!(go_duration(s), want);
        }
        for (s, want) in [
            (59, "59s"),
            (3599, "59m"),
            (172799, "47h"),
            (172800, "2d"),
            (-90, "-90s"),
        ] {
            assert_eq!(short_duration(s * 1000), want);
        }
    }

    #[test]
    fn times() {
        assert_eq!(parse_ms("1970-01-01T00:00:01.5Z"), Some(1500));
        assert_eq!(parse_ms("1970-01-01T07:00:00+07:00"), Some(0));
        assert_eq!(parse_ms("0001-01-01T00:00:00Z"), None);
        assert_eq!(parse_ms(""), None);
    }

    #[test]
    fn text() {
        let rows = vec![vec!["A".into(), "B".into()], vec!["né…".into(), "x".into()]];
        assert_eq!(table(&rows), "A    B\nné…  x\n");
        assert_eq!(truncate("abcdef", 4), "abc…");
        assert_eq!(truncate("éééé", 4), "é…");
        assert_eq!(
            json(&sorted(json!({"b": "<&>", "a": []}))),
            "{\n  \"a\": [],\n  \"b\": \"\\u003c\\u0026\\u003e\"\n}\n"
        );
    }
}
