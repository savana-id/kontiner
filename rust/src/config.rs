//! The CLI config file (~/.kontiner/config.json), shared with the Go CLI.

use crate::flags::Parsed;
use serde_json::{json, Map, Value};
use std::collections::BTreeMap;
use std::io::Write;
use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt, PermissionsExt};
use std::path::{Path, PathBuf};
use std::{env, fs, io};

pub struct Context {
    pub server: String,
    pub credentials: String,
}

#[derive(Default)]
pub struct Config {
    pub current: String,
    pub contexts: BTreeMap<String, Context>,
}

/// $KONTINER_CONFIG or ~/.kontiner/config.json.
pub fn default_path() -> PathBuf {
    let set = |k| env::var_os(k).filter(|v| !v.is_empty());
    match (set("KONTINER_CONFIG"), set("HOME")) {
        (Some(p), _) => p.into(),
        (None, Some(home)) => Path::new(&home).join(".kontiner/config.json"),
        (None, None) => ".kontiner/config.json".into(),
    }
}

impl Config {
    /// A missing file is an empty config.
    pub fn load(path: &Path) -> Result<Config, String> {
        let raw = match fs::read(path) {
            Ok(raw) => raw,
            Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(Config::default()),
            Err(e) => return Err(format!("{}: {e}", path.display())),
        };
        let bad = |m: String| format!("{}: {m}", path.display());
        let v: Value = serde_json::from_slice(&raw).map_err(|e| bad(e.to_string()))?;
        let text = |v: &Value, key: &str| match &v[key] {
            Value::Null => Ok(String::new()),
            Value::String(s) => Ok(s.clone()),
            _ => Err(bad(format!("{key} must be a string"))),
        };
        let mut cfg = Config {
            current: text(&v, "current")?,
            ..Default::default()
        };
        match &v["contexts"] {
            Value::Null => {}
            Value::Object(m) => {
                for (name, c) in m {
                    let c = Context {
                        server: text(c, "server")?,
                        credentials: text(c, "credentials")?,
                    };
                    cfg.contexts.insert(name.clone(), c);
                }
            }
            _ => return Err(bad("contexts must be an object".into())),
        }
        Ok(cfg)
    }

    /// Writes the config atomically with mode 0600.
    pub fn save(&self, path: &Path) -> io::Result<()> {
        if let Some(dir) = path.parent().filter(|d| !d.as_os_str().is_empty()) {
            fs::DirBuilder::new()
                .recursive(true)
                .mode(0o700)
                .create(dir)?;
        }
        let mut doc = Map::new();
        if !self.current.is_empty() {
            doc.insert("current".into(), json!(self.current));
        }
        let contexts: Map<String, Value> = self
            .contexts
            .iter()
            .map(|(n, c)| {
                (
                    n.clone(),
                    json!({"server": c.server, "credentials": c.credentials}),
                )
            })
            .collect();
        doc.insert("contexts".into(), Value::Object(contexts));

        let mut tmp = path.as_os_str().to_owned();
        tmp.push(".tmp");
        let mut f = fs::OpenOptions::new()
            .write(true)
            .create(true)
            .truncate(true)
            .mode(0o600)
            .open(&tmp)?;
        f.set_permissions(fs::Permissions::from_mode(0o600))?;
        f.write_all(crate::output::json(&Value::Object(doc)).as_bytes())?;
        f.sync_all()?;
        fs::rename(&tmp, path)
    }
}

/// How to reach the API.
#[derive(Debug)]
pub struct Options {
    pub server: String,
    pub ca_file: PathBuf,
    pub cert_file: PathBuf,
    pub key_file: PathBuf,
}

/// Connection flags win; what they leave out comes from the context.
pub fn resolve(p: &Parsed) -> Result<Options, String> {
    resolve_from(p, &default_path())
}

fn resolve_from(p: &Parsed, path: &Path) -> Result<Options, String> {
    let cfg = Config::load(path)?;
    let asked = p.get("context");
    let name = if asked.is_empty() {
        &cfg.current
    } else {
        asked
    };
    let ctx = cfg.contexts.get(name);
    if ctx.is_none() && !asked.is_empty() {
        return Err(format!("context {asked:?} not found in {}", path.display()));
    }
    let mut server = p.get("server").to_string();
    if server.is_empty() {
        server = ctx.map_or(String::new(), |c| c.server.clone());
    }
    let creds = ctx
        .map(|c| c.credentials.as_str())
        .filter(|c| !c.is_empty());
    let file = |flag: &str, name: &str| match (p.get(flag), creds) {
        ("", Some(dir)) => Path::new(dir).join(name),
        (f, _) => PathBuf::from(f),
    };
    let o = Options {
        server,
        ca_file: file("ca-file", "ca.crt"),
        cert_file: file("cert-file", "client.crt"),
        key_file: file("key-file", "client.key"),
    };
    if o.server.is_empty() {
        return Err("no API server: pass --server or add a context with `kt context add`".into());
    }
    if [&o.ca_file, &o.cert_file, &o.key_file]
        .iter()
        .any(|f| f.as_os_str().is_empty())
    {
        return Err("credentials missing: pass --ca-file, --cert-file, --key-file or use a context with --credentials".into());
    }
    Ok(o)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::flags;

    fn flags_of(s: &str) -> Parsed {
        let a: Vec<String> = s.split_whitespace().map(String::from).collect();
        flags::parse(&a, flags::CONN, &[]).unwrap_or_else(|_| panic!("{s}"))
    }

    #[test]
    fn save_load_resolve() {
        let dir = env::temp_dir().join(format!("kt-config-test-{}", std::process::id()));
        let path = dir.join("sub/config.json");
        let mut c = Config {
            current: "lab".into(),
            ..Default::default()
        };
        for (n, s) in [
            ("lab", "https://192.0.2.1:9433"),
            ("b", "https://192.0.2.2:9433"),
        ] {
            c.contexts.insert(
                n.into(),
                Context {
                    server: s.into(),
                    credentials: "/creds".into(),
                },
            );
        }
        c.save(&path).unwrap();
        assert_eq!(
            fs::metadata(&path).unwrap().permissions().mode() & 0o777,
            0o600
        );

        let o = resolve_from(&flags_of(""), &path).unwrap();
        assert_eq!(
            (o.server.as_str(), o.key_file.to_str()),
            ("https://192.0.2.1:9433", Some("/creds/client.key"))
        );
        let o = resolve_from(&flags_of("--context b --ca-file /x"), &path).unwrap();
        assert_eq!(
            (o.server.as_str(), o.ca_file.to_str()),
            ("https://192.0.2.2:9433", Some("/x"))
        );
        assert!(resolve_from(&flags_of("--context nope"), &path)
            .unwrap_err()
            .contains("not found"));
        assert!(resolve_from(&flags_of(""), &dir.join("none"))
            .unwrap_err()
            .contains("no API server"));
        fs::remove_dir_all(&dir).unwrap();
    }
}
