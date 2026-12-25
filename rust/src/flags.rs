//! Flags parsed as Go's flag package does: -x and --x are the same, a value
//! follows or is joined with "=", and flags may come before or after a name.

use std::collections::HashMap;

pub enum Error {
    Help,
    Invalid(String),
}

#[derive(Default, Debug)]
pub struct Parsed {
    values: HashMap<&'static str, String>,
    pub names: Vec<String>,
}

impl Parsed {
    pub fn get(&self, name: &str) -> &str {
        self.values.get(name).map_or("", String::as_str)
    }
}

/// Connection flags of every command that calls the API.
pub const CONN: &[(&str, &str)] = &[
    ("context", "context"),
    ("server", "server"),
    ("ca-file", "ca-file"),
    ("cert-file", "cert-file"),
    ("key-file", "key-file"),
];

/// Parses args. `valued` maps accepted spellings to a flag's canonical name;
/// `switches` are flags without a value, stored as "true".
pub fn parse(
    args: &[String],
    valued: &[(&'static str, &'static str)],
    switches: &[&'static str],
) -> Result<Parsed, Error> {
    let mut out = Parsed::default();
    let mut it = args.iter();
    while let Some(a) = it.next() {
        if a == "--" {
            out.names.extend(it.cloned());
            break;
        }
        if !a.starts_with('-') || a == "-" {
            out.names.push(a.clone());
            continue;
        }
        let body = a.strip_prefix("--").unwrap_or_else(|| &a[1..]);
        let (name, joined) = match body.split_once('=') {
            Some((n, v)) => (n, Some(v.to_string())),
            None => (body, None),
        };
        if let Some((_, canonical)) = valued.iter().find(|(n, _)| *n == name) {
            let value = match joined {
                Some(v) => v,
                None => it
                    .next()
                    .cloned()
                    .ok_or_else(|| Error::Invalid(format!("flag needs an argument: -{name}")))?,
            };
            out.values.insert(canonical, value);
        } else if let Some(s) = switches.iter().find(|s| **s == name) {
            match joined.as_deref() {
                None | Some("true" | "1" | "t" | "T" | "TRUE" | "True") => {
                    out.values.insert(s, "true".into());
                }
                Some("false" | "0" | "f" | "F" | "FALSE" | "False") => {
                    out.values.remove(s);
                }
                Some(v) => {
                    return Err(Error::Invalid(format!(
                        "invalid boolean value {v:?} for -{name}"
                    )))
                }
            }
        } else if name == "h" || name == "help" {
            return Err(Error::Help);
        } else {
            return Err(Error::Invalid(format!(
                "flag provided but not defined: -{name}"
            )));
        }
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(s: &str) -> Vec<String> {
        s.split_whitespace().map(String::from).collect()
    }

    #[test]
    fn name_and_flags_in_any_order() {
        for s in [
            "web -o json --box shop",
            "-o=json web -box shop",
            "--box=shop --output json web",
        ] {
            let p = parse(
                &args(s),
                &[("o", "output"), ("output", "output"), ("box", "box")],
                &[],
            )
            .unwrap_or_else(|_| panic!("{s}"));
            assert_eq!((p.get("output"), p.get("box")), ("json", "shop"), "{s}");
            assert_eq!(p.names, ["web"], "{s}");
        }
    }

    #[test]
    fn rejects_unknown_and_missing() {
        assert!(matches!(
            parse(&args("--nope"), &[], &[]),
            Err(Error::Invalid(_))
        ));
        assert!(matches!(
            parse(&args("--box"), &[("box", "box")], &[]),
            Err(Error::Invalid(_))
        ));
        assert!(matches!(parse(&args("-h"), &[], &[]), Err(Error::Help)));
    }
}
