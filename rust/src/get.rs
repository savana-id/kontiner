//! `kt get`: tables and JSON of what the master knows.

use crate::client::{Client, Error};
use crate::output::{go_duration, json, now_ms, parse_ms, short_duration, sorted, table, truncate};
use crate::{config, exit, flags};
use serde_json::Value;

/// A node is Ready if it reported within this time (internal/cluster).
const HEARTBEAT_GRACE_MS: i64 = 30_000;

type Cell = fn(&Value, i64) -> String;

enum Col {
    Field(&'static str),
    Age(&'static str),
    With(Cell),
}
use Col::{Age, Field, With};

struct Kind {
    name: &'static str,
    aliases: &'static [&'static str],
    path: &'static str,
    columns: &'static [(&'static str, Col)],
}

const KINDS: &[Kind] = &[
    Kind {
        name: "nodes",
        aliases: &["node", "no"],
        path: "/api/v1/nodes",
        columns: &[
            ("NAME", With(|m, _| any(&m["name"]))),
            ("STATUS", With(node_status)),
            ("VERSION", With(|m, _| any(&m["agentVersion"]))),
            ("ARCH", With(|m, _| any(&m["arch"]))),
            ("LAST HEARTBEAT", With(heartbeat)),
        ],
    },
    Kind {
        name: "boxes",
        aliases: &["box", "bx"],
        path: "/api/v1/boxes",
        columns: &[
            ("NAME", Field("name")),
            ("REVISION", With(|m, _| int(m, "revision"))),
            (
                "LAST GOOD",
                With(|m, _| {
                    if m["lastSucceededRevision"].as_i64() > Some(0) {
                        int(m, "lastSucceededRevision")
                    } else {
                        String::new()
                    }
                }),
            ),
            ("LAST OPERATION", Field("lastOperationPhase")),
            (
                "READY",
                With(|m, _| format!("{}/{}", int(m, "ready"), int(m, "instances"))),
            ),
            ("UPDATED", With(updated)),
        ],
    },
    Kind {
        name: "external-secrets",
        aliases: &["external-secret", "externalsecret", "externalsecrets", "es"],
        path: "/api/v1/external-secrets",
        columns: &[
            ("BOX", Field("box")),
            ("NAME", Field("name")),
            ("VAULT PATH", Field("vaultPath")),
        ],
    },
    Kind {
        name: "secrets",
        aliases: &["secret"],
        path: "/api/v1/secrets",
        columns: &[
            ("BOX", Field("box")),
            ("NAME", Field("name")),
            ("KEYS", Field("keys")),
            ("SOURCE VERSION", Field("sourceVersion")),
            ("AGE", Age("updatedAt")),
        ],
    },
    Kind {
        name: "configs",
        aliases: &["config", "cfg"],
        path: "/api/v1/configs",
        columns: &[
            ("BOX", Field("box")),
            ("NAME", Field("name")),
            ("KEYS", Field("keys")),
            ("AGE", Age("updatedAt")),
        ],
    },
    Kind {
        name: "workloads",
        aliases: &["workload", "wl"],
        path: "/api/v1/workloads",
        columns: &[
            ("BOX", Field("box")),
            ("NAME", Field("name")),
            ("IMAGE", Field("image")),
            (
                "READY",
                With(|m, _| format!("{}/{}", field(m, "ready"), field(m, "replicas"))),
            ),
            ("INSTANCES", Field("instances")),
            ("REVISION", Field("revision")),
        ],
    },
    Kind {
        name: "services",
        aliases: &["service", "svc"],
        path: "/api/v1/services",
        columns: &[
            ("BOX", Field("box")),
            ("NAME", Field("name")),
            ("WORKLOAD", Field("workload")),
            ("PROTOCOL", Field("protocol")),
            (
                "PORT",
                With(|m, _| format!("{}->{}", field(m, "port"), field(m, "targetPort"))),
            ),
            ("TYPE", Field("type")),
            ("NODEPORT", Field("nodePort")),
            ("SHARED", Field("shareWith")),
            ("ENDPOINTS", Field("endpoints")),
        ],
    },
    Kind {
        name: "ingresses",
        aliases: &["ingress", "ing"],
        path: "/api/v1/ingresses",
        columns: &[
            ("BOX", Field("box")),
            ("NAME", Field("name")),
            ("HOST", Field("host")),
            ("PATH", Field("path")),
            ("SERVICE", Field("service")),
            ("TLS", Field("tlsRef")),
            ("BACKENDS", Field("backends")),
        ],
    },
    Kind {
        name: "volumes",
        aliases: &["volume", "vol"],
        path: "/api/v1/volumes",
        columns: &[
            ("NAME", Field("name")),
            (
                "STATUS",
                With(|m, _| {
                    if m["status"] == "Creating" {
                        format!("Creating on {}", field(m, "requestedOn"))
                    } else {
                        field(m, "status")
                    }
                }),
            ),
            ("BOX", Field("box")),
            ("NODES", Field("nodes")),
            ("OWNER", Field("owner")),
            ("GENERATION", Field("generation")),
            ("USED BY", Field("usedBy")),
        ],
    },
    Kind {
        name: "cronjobs",
        aliases: &["cronjob", "cj", "cron"],
        path: "/api/v1/cronjobs",
        columns: &[
            ("BOX", Field("box")),
            ("NAME", Field("name")),
            (
                "SCHEDULE",
                With(|m, _| match field(m, "timeZone") {
                    z if z.is_empty() => field(m, "schedule"),
                    z => format!("{} ({z})", field(m, "schedule")),
                }),
            ),
            ("SUSPEND", Field("suspend")),
            ("ACTIVE", Field("active")),
            ("LAST", With(last_run)),
            ("NEXT", With(next_run)),
        ],
    },
    Kind {
        name: "instances",
        aliases: &["instance", "inst", "ins"],
        path: "/api/v1/instances",
        columns: &[
            ("ID", Field("id")),
            ("BOX", Field("box")),
            ("WORKLOAD", Field("workload")),
            ("REVISION", Field("revision")),
            ("NODE", Field("node")),
            ("IP", Field("ip")),
            (
                "PHASE",
                With(|m, _| {
                    field(m, "phase")
                        + if m["stopping"] == true {
                            " (stopping)"
                        } else {
                            ""
                        }
                }),
            ),
            ("READY", Field("ready")),
            ("AGE", Age("createdAt")),
        ],
    },
    Kind {
        name: "kinds",
        aliases: &["kind", "crd", "crds"],
        path: "/api/v1/kinds",
        columns: &[
            ("KIND", Field("kind")),
            (
                "APIVERSION",
                With(|m, _| format!("{}/{}", any(&m["group"]), any(&m["version"]))),
            ),
            ("OWNER", Field("owner")),
            ("UPDATED", Age("updatedAt")),
        ],
    },
    Kind {
        name: "plugins",
        aliases: &["plugin"],
        path: "/api/v1/plugins",
        columns: &[
            ("NAME", Field("name")),
            ("BOX", Field("box")),
            ("VERSION", Field("version")),
            ("KINDS", Field("kinds")),
            (
                "AGENT",
                With(|m, _| {
                    if m["agent"].is_null() {
                        String::new()
                    } else {
                        format!("{}-agent", any(&m["name"]))
                    }
                }),
            ),
        ],
    },
    Kind {
        name: "operations",
        aliases: &["operation", "op", "ops"],
        path: "/api/v1/operations",
        columns: &[
            ("ID", Field("id")),
            ("TYPE", Field("type")),
            ("TARGET", Field("target")),
            ("PHASE", Field("phase")),
            ("AGE", Age("createdAt")),
            ("REASON", With(|m, _| truncate(&field(m, "reason"), 60))),
        ],
    },
];

impl Kind {
    fn find(s: &str) -> Option<&'static Kind> {
        let s = s.to_lowercase();
        KINDS
            .iter()
            .find(|k| k.name == s || k.aliases.contains(&s.as_str()))
    }
    /// The field that names one item.
    fn key(&self) -> &'static str {
        match self.name {
            "instances" | "operations" => "id",
            "kinds" => "kind",
            _ => "name",
        }
    }
    fn box_scoped(&self) -> bool {
        !matches!(
            self.name,
            "nodes" | "boxes" | "operations" | "kinds" | "plugins"
        )
    }
    fn title(&self) -> &'static str {
        match self.name {
            "external-secrets" => "externalsecret",
            _ => self.aliases[0],
        }
    }
}

fn usage() -> String {
    let mut s = String::from("Usage: kt get KIND [NAME] [--box NAME] [--workload NAME] [-o text|json]\nKinds (and accepted short names):");
    for k in KINDS {
        s += &format!("\n  {:<11} {}", k.name, k.aliases.join(", "));
    }
    s
}

pub fn run(args: &[String]) -> i32 {
    let Some(word) = args.first().filter(|a| !a.starts_with('-')) else {
        eprintln!("{}", usage());
        return exit::INVALID;
    };
    let Some(k) = Kind::find(word) else {
        eprintln!(
            "unknown kind {word:?} (objects of plugin kinds are only in the Go CLI so far)\n{}",
            usage()
        );
        return exit::INVALID;
    };
    let mut valued = vec![("output", "output"), ("o", "output")];
    valued.extend_from_slice(flags::CONN);
    if k.box_scoped() {
        valued.extend([("box", "box"), ("b", "box")]);
    }
    if matches!(k.name, "instances" | "services") {
        valued.extend([("workload", "workload"), ("w", "workload")]);
    }
    let p = match flags::parse(&args[1..], &valued, &[]) {
        Ok(p) => p,
        Err(flags::Error::Help) => {
            eprintln!("{}", usage());
            return exit::OK;
        }
        Err(flags::Error::Invalid(m)) => {
            eprintln!("kt get {}: {m}", k.name);
            return exit::INVALID;
        }
    };
    if let Some(extra) = p.names.get(1) {
        eprintln!("kt get {}: unexpected argument {extra:?}", k.name);
        return exit::INVALID;
    }
    let as_json = match p.get("output") {
        // One Box's Secrets print as JSON unless asked otherwise, as in Go.
        "" => k.name == "secrets" && !p.get("box").is_empty(),
        "text" => false,
        "json" => true,
        "yaml" | "yml" => {
            eprintln!("-o yaml is not in the Rust CLI yet; use -o json or the Go kt");
            return exit::INVALID;
        }
        o => {
            eprintln!("--output must be text, json, or yaml (got {o:?})");
            return exit::INVALID;
        }
    };
    let (name, bx, wl) = (
        p.names.first().map_or("", String::as_str),
        p.get("box"),
        p.get("workload"),
    );
    // One Box's Secrets have their own endpoint: a deployer may read only that.
    let scoped = k.name == "secrets" && !bx.is_empty();
    if scoped && !valid_name(bx) {
        eprintln!("invalid Box name");
        return exit::INVALID;
    }
    let path = if scoped {
        format!("/api/v1/boxes/{bx}/secrets")
    } else {
        k.path.into()
    };

    let client = match config::resolve(&p).and_then(|o| Client::new(&o)) {
        Ok(c) => c,
        Err(e) => {
            eprintln!("{e}");
            return exit::UNREACHABLE;
        }
    };
    let mut items = match client.get(&path).and_then(items) {
        Ok(i) => i,
        Err(e) => {
            eprintln!("{e}");
            return e.exit_code();
        }
    };
    let is = |it: &Value, key: &str, want: &str| want.is_empty() || it[key] == want;
    items.retain(|it| {
        (scoped || is(it, "box", bx)) && is(it, "workload", wl) && is(it, k.key(), name)
    });

    let in_box = if bx.is_empty() {
        String::new()
    } else {
        format!(" in box {bx}")
    };
    if !name.is_empty() && items.is_empty() {
        eprintln!("{} {name} not found{in_box}", k.title());
        if k.name == "instances" {
            eprintln!("NAME is an instance ID; to list the instances of a Box or Workload, use --box NAME or --workload NAME");
        }
        return exit::FAILED;
    }
    if as_json {
        // Boxes and one Box's Secrets keep the API's field order.
        let list = Value::Array(items);
        print!(
            "{}",
            json(&if k.name == "boxes" || scoped {
                list
            } else {
                sorted(list)
            })
        );
        return exit::OK;
    }
    if items.is_empty() && k.name != "nodes" {
        if k.name != "boxes" {
            let of = if wl.is_empty() {
                String::new()
            } else {
                format!(" of workload {wl}")
            };
            eprintln!("no {}{of}{in_box}", k.name);
            return exit::OK;
        }
        eprintln!("no boxes (apply one with: kt apply -f FILE)");
    }
    let now = now_ms();
    let mut rows = vec![k
        .columns
        .iter()
        .map(|(h, _)| h.to_string())
        .collect::<Vec<_>>()];
    for it in &mut items {
        if scoped {
            it["box"] = bx.into();
        }
        rows.push(k.columns.iter().map(|(_, c)| cell(c, it, now)).collect());
    }
    print!("{}", table(&rows));
    exit::OK
}

fn items(mut v: Value) -> Result<Vec<Value>, Error> {
    match v["items"].take() {
        Value::Array(l) if l.iter().all(Value::is_object) => Ok(l),
        Value::Null => Ok(vec![]),
        _ => Err(Error::Decode(
            "invalid reply from the API: items is not a list of objects".into(),
        )),
    }
}

fn valid_name(s: &str) -> bool {
    let edge = |c: Option<char>| c.is_some_and(|c| c.is_ascii_lowercase() || c.is_ascii_digit());
    s.len() <= 63
        && edge(s.chars().next())
        && edge(s.chars().last())
        && s.chars()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-')
}

fn cell(c: &Col, m: &Value, now: i64) -> String {
    let s = match c {
        Field(key) => field(m, key),
        Age(key) => age(m, key, now),
        With(f) => f(m, now),
    };
    if s.is_empty() {
        "-".into()
    } else {
        s
    }
}

/// A JSON value as text; what is missing is empty and lists are sorted.
fn field(m: &Value, key: &str) -> String {
    match &m[key] {
        Value::Null => String::new(),
        Value::Number(n) if key == "generation" && n.as_f64() == Some(0.0) => String::new(),
        Value::Array(l) => {
            let mut s: Vec<String> = l.iter().map(any).collect();
            s.sort();
            s.join(",")
        }
        v => any(v),
    }
}

fn any(v: &Value) -> String {
    match v {
        Value::Null => "<nil>".into(),
        Value::String(s) => s.clone(),
        v => v.to_string(),
    }
}

fn int(m: &Value, key: &str) -> String {
    m[key].as_i64().unwrap_or(0).to_string()
}

fn age(m: &Value, key: &str, now: i64) -> String {
    m[key]
        .as_str()
        .and_then(parse_ms)
        .map_or(String::new(), |t| short_duration(now - t))
}

fn updated(m: &Value, now: i64) -> String {
    let t = m["updatedAt"].as_str().and_then(parse_ms);
    t.map_or(String::new(), |t| {
        format!("{} ago", go_duration((now - t) / 1000))
    })
}

fn node_status(m: &Value, now: i64) -> String {
    let fresh = m["lastHeartbeat"]
        .as_str()
        .and_then(parse_ms)
        .is_some_and(|t| now - t <= HEARTBEAT_GRACE_MS);
    let mut flags = if fresh { vec![] } else { vec!["NotReady"] };
    flags.extend(
        ["fenced", "draining", "cordoned", "diskPressure"]
            .iter()
            .filter(|f| m[**f] == true),
    );
    if flags.is_empty() {
        "Ready".into()
    } else {
        flags.join(",")
    }
}

fn heartbeat(m: &Value, now: i64) -> String {
    let t = m["lastHeartbeat"].as_str().and_then(parse_ms);
    t.map_or("never".into(), |t| {
        format!("{} ago", go_duration((now - t + 500).div_euclid(1000)))
    })
}

fn last_run(m: &Value, now: i64) -> String {
    match m["runs"].as_array().and_then(|r| r.last()) {
        Some(r) => format!("{} {} ago", field(r, "phase"), age(r, "scheduled", now)),
        None => String::new(),
    }
}

fn next_run(m: &Value, now: i64) -> String {
    let w = field(m, "waiting");
    if !w.is_empty() {
        return format!("waiting: {}", truncate(&w, 50));
    }
    m["nextSchedule"]
        .as_str()
        .and_then(parse_ms)
        .map_or(String::new(), |t| format!("in {}", short_duration(t - now)))
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    const NOW: i64 = 1_000_000_000;

    fn row(kind: &str, m: Value) -> Vec<String> {
        Kind::find(kind)
            .unwrap()
            .columns
            .iter()
            .map(|(_, c)| cell(c, &m, NOW))
            .collect()
    }

    #[test]
    fn spellings_are_unique() {
        let mut all: Vec<&str> = KINDS
            .iter()
            .flat_map(|k| k.aliases.iter().copied().chain([k.name]))
            .collect();
        let n = all.len();
        all.sort();
        all.dedup();
        assert_eq!(all.len(), n);
        assert_eq!(Kind::find("SVC").unwrap().name, "services");
    }

    #[test]
    fn nodes() {
        // NOW is 1970-01-12T13:46:40Z.
        let n = |hb: &str| json!({"name": "a", "agentVersion": "1", "arch": "amd64", "lastHeartbeat": hb, "cordoned": true, "fenced": false});
        assert_eq!(
            row("nodes", n("1970-01-12T13:46:38.6Z")),
            ["a", "cordoned", "1", "amd64", "1s ago"]
        );
        assert_eq!(
            row("nodes", n("1970-01-12T13:46:00Z"))[1],
            "NotReady,cordoned"
        );
        assert_eq!(row("nodes", n("0001-01-01T00:00:00Z"))[4], "never");
    }

    #[test]
    fn cells() {
        assert_eq!(
            row(
                "vol",
                json!({"name": "d", "status": "Creating", "requestedOn": "n1", "generation": 0, "nodes": ["b", "a"]})
            ),
            ["d", "Creating on n1", "-", "a,b", "-", "-", "-"]
        );
        assert_eq!(
            row(
                "box",
                json!({"name": "s", "revision": 3, "ready": 1, "instances": 2, "updatedAt": "1970-01-12T12:46:39Z"})
            ),
            ["s", "3", "-", "-", "1/2", "1h0m1s ago"]
        );
        let cj = json!({"box": "b", "name": "c", "schedule": "* * * * *", "timeZone": "Asia/Jakarta", "suspend": false, "active": 0,
            "runs": [{"phase": "Succeeded", "scheduled": "1970-01-12T13:44:40Z"}], "nextSchedule": "1970-01-12T13:47:10Z"});
        assert_eq!(
            row("cj", cj)[2..],
            [
                "* * * * * (Asia/Jakarta)",
                "false",
                "0",
                "Succeeded 2m ago",
                "in 30s"
            ]
        );
    }

    #[test]
    fn names() {
        assert!(valid_name("web-v2") && valid_name("a"));
        assert!(
            !valid_name("")
                && !valid_name("-a")
                && !valid_name("a/..")
                && !valid_name(&"a".repeat(64))
        );
    }
}
