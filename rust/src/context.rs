//! `kt context`: saved API endpoints.

use crate::client::Client;
use crate::config::{default_path, Config, Context, Options};
use crate::flags;
use std::path::{Component, Path, PathBuf};

const USAGE: &str = "Usage: kt context add NAME --server URL --credentials DIR [--use] | context use NAME | context remove NAME | context list";

pub fn run(args: &[String]) -> i32 {
    match command(args) {
        Ok(()) => 0,
        Err((code, msg)) => {
            eprintln!("{msg}");
            code
        }
    }
}

fn command(args: &[String]) -> Result<(), (i32, String)> {
    let usage = || (2, USAGE.to_string());
    let failed = |m: String| (1, m);
    let sub = args.first().ok_or_else(usage)?;
    let valued = [
        ("config", "config"),
        ("server", "server"),
        ("credentials", "credentials"),
    ];
    let p = flags::parse(&args[1..], &valued, &["use"]).map_err(|e| match e {
        flags::Error::Help => usage(),
        flags::Error::Invalid(m) => (2, format!("{m}\n{USAGE}")),
    })?;
    if p.names.len() > 1 {
        return Err(usage());
    }
    let name = p.names.first().cloned().unwrap_or_default();
    let path = match p.get("config") {
        "" => default_path(),
        f => PathBuf::from(f),
    };
    let mut cfg = Config::load(&path).map_err(failed)?;
    let not_found = || failed(format!("context {name:?} not found"));
    match sub.as_str() {
        "list" => {
            for (n, c) in &cfg.contexts {
                println!(
                    "{} {n}\t{}",
                    if *n == cfg.current { "*" } else { " " },
                    c.server
                );
            }
            return Ok(());
        }
        "add" => {
            let (server, creds) = (p.get("server"), p.get("credentials"));
            if name.is_empty() || server.is_empty() || creds.is_empty() {
                return Err(usage());
            }
            let dir = absolute(Path::new(creds)).map_err(|e| failed(e.to_string()))?;
            // Building a client checks the URL and all three files.
            Client::new(&Options {
                server: server.into(),
                ca_file: dir.join("ca.crt"),
                cert_file: dir.join("client.crt"),
                key_file: dir.join("client.key"),
            })
            .map_err(failed)?;
            let ctx = Context {
                server: server.into(),
                credentials: dir.to_string_lossy().into_owned(),
            };
            cfg.contexts.insert(name.clone(), ctx);
            if !p.get("use").is_empty() || cfg.current.is_empty() {
                cfg.current = name.clone();
            }
        }
        "use" => {
            if !cfg.contexts.contains_key(&name) {
                return Err(not_found());
            }
            cfg.current = name.clone();
        }
        "remove" | "rm" => {
            // Only the entry goes: the credentials directory is left in place.
            cfg.contexts.remove(&name).ok_or_else(not_found)?;
            if cfg.current == name {
                cfg.current.clear();
                println!("removed the current context {name:?}; choose another with: kt context use NAME");
            }
        }
        _ => return Err(usage()),
    }
    cfg.save(&path)
        .map_err(|e| failed(format!("{}: {e}", path.display())))?;
    println!("context {name:?} saved (current: {})", cfg.current);
    Ok(())
}

/// An absolute path without . and .., as Go's filepath.Abs returns.
fn absolute(p: &Path) -> std::io::Result<PathBuf> {
    let mut out = PathBuf::new();
    for c in std::env::current_dir()?.join(p).components() {
        match c {
            Component::ParentDir => {
                out.pop();
            }
            Component::CurDir => {}
            c => out.push(c),
        }
    }
    Ok(out)
}
