//! `kt` in Rust. The Go CLI stays the released one until this covers it.

mod client;
mod config;
mod context;
mod flags;
mod get;
mod output;

/// Exit codes shared with the Go CLI (internal/deploy/result.go).
pub mod exit {
    pub const OK: i32 = 0;
    pub const FAILED: i32 = 1;
    pub const INVALID: i32 = 2;
    pub const UNREACHABLE: i32 = 4;
    pub const CONFLICT: i32 = 5;
}

const USAGE: &str = "kt (Rust port, in progress)

Usage: kt <command> [options]

  kt get KIND [NAME]    List resources (-o text|json)
  kt context            Manage saved API endpoints: add, use, remove, list
  kt version            Print the version

Every other command is still only in the Go CLI.
";

fn main() {
    let args: Vec<String> = std::env::args().skip(1).collect();
    std::process::exit(run(&args));
}

fn run(args: &[String]) -> i32 {
    let Some(cmd) = args.first() else {
        print!("{USAGE}");
        return exit::OK;
    };
    match cmd.as_str() {
        "help" | "--help" | "-h" => {
            print!("{USAGE}");
            exit::OK
        }
        "version" | "--version" => {
            println!("{}-rust", env!("CARGO_PKG_VERSION"));
            exit::OK
        }
        "get" => get::run(&args[1..]),
        "context" => context::run(&args[1..]),
        other => {
            eprintln!("{other:?} is not in the Rust CLI yet; use the Go kt for it.");
            exit::INVALID
        }
    }
}
