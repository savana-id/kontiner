//! The master API over mTLS.

use crate::config::Options;
use crate::exit;
use rustls::pki_types::{pem::PemObject, CertificateDer, PrivateKeyDer};
use serde_json::Value;
use std::io::Read;
use std::os::unix::fs::PermissionsExt;
use std::sync::Arc;
use std::time::Duration;
use std::{error, fs, io};

const DIAL_TIMEOUT: Duration = Duration::from_secs(5);
const READ_TIMEOUT: Duration = Duration::from_secs(30);
const MAX_REPLY: u64 = 8 << 20;

pub struct Client {
    base: String,
    addr: String,
    agent: ureq::Agent,
}

#[derive(Debug)]
pub enum Error {
    Api {
        status: u16,
        code: String,
        message: String,
        problems: Vec<String>,
    },
    Transport(String),
    Decode(String),
}

impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Error::Api {
                status,
                code,
                message,
                problems,
            } => {
                write!(f, "{message} ({status} {code})")?;
                problems.iter().try_for_each(|p| write!(f, "\n  - {p}"))
            }
            Error::Transport(e) => write!(f, "cannot reach the API: {e}"),
            Error::Decode(e) => f.write_str(e),
        }
    }
}

impl Error {
    pub fn exit_code(&self) -> i32 {
        match self {
            Error::Transport(_)
            | Error::Api {
                status: 401 | 403, ..
            } => exit::UNREACHABLE,
            Error::Api { status: 409, .. } => exit::CONFLICT,
            Error::Api { status: 400, .. } => exit::INVALID,
            _ => exit::FAILED,
        }
    }
}

/// Splits https://HOST[:PORT][/...] into its base URL and dial address.
fn endpoint(server: &str) -> Option<(String, String)> {
    let rest = server.strip_prefix("https://")?;
    let host = rest
        .split(['/', '?', '#'])
        .next()
        .filter(|h| !h.is_empty() && !h.contains('@'))?;
    let has_port = host.rsplit_once(':').is_some_and(|(_, p)| !p.contains(']'));
    let addr = if has_port {
        host.to_string()
    } else {
        format!("{host}:443")
    };
    Some((format!("https://{host}"), addr))
}

impl Client {
    pub fn new(o: &Options) -> Result<Client, String> {
        let (base, addr) = endpoint(&o.server)
            .ok_or_else(|| format!("server {:?} must be an https:// URL", o.server))?;
        let read = |p: &std::path::Path| fs::read(p).map_err(|e| format!("{}: {e}", p.display()));
        let certs = |p: &std::path::Path| -> Result<Vec<CertificateDer<'static>>, String> {
            let list: Result<Vec<_>, _> = CertificateDer::pem_slice_iter(&read(p)?).collect();
            match list {
                Ok(l) if !l.is_empty() => Ok(l),
                _ => Err(format!("{}: no certificate", p.display())),
            }
        };
        let mut roots = rustls::RootCertStore::empty();
        for c in certs(&o.ca_file)? {
            roots
                .add(c)
                .map_err(|e| format!("{}: {e}", o.ca_file.display()))?;
        }
        // The key must be mode 0600 or stricter, as the master writes it.
        let key_path = o.key_file.display();
        let mode = fs::metadata(&o.key_file)
            .map_err(|e| format!("{key_path}: {e}"))?
            .permissions()
            .mode()
            & 0o777;
        if mode & 0o077 != 0 {
            return Err(format!(
                "{key_path} is readable by others (mode {mode:04o}): run chmod 600 {key_path}"
            ));
        }
        let key = PrivateKeyDer::from_pem_slice(&read(&o.key_file)?)
            .map_err(|e| format!("{key_path}: {e}"))?;

        // The server is verified against the cluster CA only, never the
        // system roots, and must be named by its certificate. There is no
        // option to skip that, no proxy, and no redirect is followed.
        let tls = rustls::ClientConfig::builder_with_provider(Arc::new(
            rustls::crypto::aws_lc_rs::default_provider(),
        ))
        .with_protocol_versions(&[&rustls::version::TLS13])
        .map_err(|e| e.to_string())?
        .with_root_certificates(roots)
        .with_client_auth_cert(certs(&o.cert_file)?, key)
        .map_err(|e| format!("{}: {e}", o.cert_file.display()))?;
        let agent = ureq::AgentBuilder::new()
            .tls_config(Arc::new(tls))
            .https_only(true)
            .redirects(0)
            .timeout_connect(DIAL_TIMEOUT)
            .timeout_read(READ_TIMEOUT)
            .timeout_write(READ_TIMEOUT)
            .build();
        Ok(Client { base, addr, agent })
    }

    pub fn get(&self, path: &str) -> Result<Value, Error> {
        let url = format!("{}{path}", self.base);
        let res = match self.agent.get(&url).call() {
            Ok(r) | Err(ureq::Error::Status(_, r)) => r,
            Err(ureq::Error::Transport(t)) => return Err(self.transport(&url, &t)),
        };
        let status = res.status();
        if (300..400).contains(&status) {
            return Err(Error::Transport(format!(
                "the API redirected {url}: refused (the client never follows redirects)"
            )));
        }
        let mut raw = Vec::new();
        res.into_reader()
            .take(MAX_REPLY)
            .read_to_end(&mut raw)
            .map_err(|e| Error::Transport(e.to_string()))?;
        if status / 100 != 2 {
            return Err(api_error(status, &raw));
        }
        serde_json::from_slice(&raw)
            .map_err(|e| Error::Decode(format!("invalid reply from the API: {e}")))
    }

    fn transport(&self, url: &str, t: &ureq::Transport) -> Error {
        let mut cause: Option<&(dyn error::Error + 'static)> = error::Error::source(t);
        let mut timed_out = false;
        while let Some(e) = cause {
            timed_out |= e
                .downcast_ref::<io::Error>()
                .is_some_and(|e| e.kind() == io::ErrorKind::TimedOut);
            cause = e.source();
        }
        if timed_out && t.kind() == ureq::ErrorKind::ConnectionFailed {
            return Error::Transport(format!(
                "GET {url}: no answer from {} within {}s; check that the master is up and that this is its address (kt context list)",
                self.addr,
                DIAL_TIMEOUT.as_secs()
            ));
        }
        Error::Transport(t.to_string())
    }
}

fn api_error(status: u16, raw: &[u8]) -> Error {
    let v: Value = serde_json::from_slice(raw).unwrap_or(Value::Null);
    let e = &v["error"];
    match e["code"].as_str().filter(|c| !c.is_empty()) {
        Some(code) => Error::Api {
            status,
            code: code.into(),
            message: e["message"].as_str().unwrap_or("").into(),
            problems: e["problems"]
                .as_array()
                .map(|l| {
                    l.iter()
                        .filter_map(|p| p.as_str().map(String::from))
                        .collect()
                })
                .unwrap_or_default(),
        },
        None => Error::Api {
            status,
            code: "unknown".into(),
            message: format!("HTTP {status}"),
            problems: vec![],
        },
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn endpoints() {
        let ok = |s: &str| endpoint(s).unwrap();
        assert_eq!(
            ok("https://192.0.2.1:9433/x"),
            ("https://192.0.2.1:9433".into(), "192.0.2.1:9433".into())
        );
        assert_eq!(ok("https://[2001:db8::1]").1, "[2001:db8::1]:443");
        for bad in ["http://a", "https://", "a:1", "https://user@a"] {
            assert!(endpoint(bad).is_none(), "{bad}");
        }
    }

    #[test]
    fn errors_map_to_exit_codes() {
        let e = api_error(
            409,
            br#"{"error":{"code":"busy","message":"in progress","problems":["x"]}}"#,
        );
        assert_eq!(
            (e.to_string().as_str(), e.exit_code()),
            ("in progress (409 busy)\n  - x", exit::CONFLICT)
        );
        assert_eq!(api_error(403, b"nope").exit_code(), exit::UNREACHABLE);
        assert_eq!(api_error(500, b"").exit_code(), exit::FAILED);
    }
}
