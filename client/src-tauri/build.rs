/// Tauri resolves externalBin by Rust target triple, including when the
/// packaging host and target have different architectures.
fn build_runner() {
    use std::env;
    use std::path::PathBuf;
    use std::process::Command;
    use std::time::{SystemTime, UNIX_EPOCH};

    let target = env::var("TARGET").unwrap();
    let os = env::var("CARGO_CFG_TARGET_OS").unwrap();
    let goos = match os.as_str() {
        "macos" => "darwin",
        "linux" | "windows" => &os,
        _ => panic!("unsupported connector target: {target}"),
    };
    let goarch = match env::var("CARGO_CFG_TARGET_ARCH").unwrap().as_str() {
        "x86_64" => "amd64",
        "aarch64" => "arm64",
        _ => panic!("unsupported connector target: {target}"),
    };
    let suffix = if goos == "windows" { ".exe" } else { "" };
    let root = PathBuf::from(env::var_os("CARGO_MANIFEST_DIR").unwrap());
    let binary = root.join(format!("binaries/guild-runner-{target}{suffix}"));
    println!("cargo:rerun-if-changed={}", binary.display());
    let server = root.join("../../server");
    for path in ["cmd/guild-runner", "pkg", "assets", "go.mod", "go.sum"] {
        println!("cargo:rerun-if-changed={}", server.join(path).display());
    }
    println!("cargo:rerun-if-env-changed=GUILD_RUNNER_PUBLIC_KEY");
    println!("cargo:rerun-if-env-changed=GUILD_RUNNER_VERSION");
    let key = env::var("GUILD_RUNNER_PUBLIC_KEY").unwrap_or_default();
    let version = env::var("GUILD_RUNNER_VERSION").unwrap_or_else(|_| {
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_secs()
            .to_string()
    });
    assert!(version.parse::<u64>().is_ok_and(|n| n > 0) && !key.contains(char::is_whitespace));
    let status = Command::new("go")
        .current_dir(server)
        .env("GOOS", goos)
        .env("GOARCH", goarch)
        .env("CGO_ENABLED", "0")
        .args(["build", "-trimpath", "-ldflags"])
        .arg(format!(
            "-X main.connectorVersion={version} -X main.connectorPublicKey={key}"
        ))
        .arg("-o")
        .arg(binary)
        .arg("./cmd/guild-runner")
        .status()
        .expect("Go is required to build the bundled Machine connector");
    assert!(status.success(), "guild-runner build failed");
}

fn main() {
    build_runner();
    // Every app command the webview may invoke. Declaring the list makes
    // each command opt-in: capabilities/default.json grants exactly these,
    // and a command not granted there is not callable from the webview.
    const COMMANDS: &[&str] = &[
        "check_update_now",
        "update_status",
        "set_update_channel",
        "start_engine",
        "rpc_submit",
        "list_wsl_distros",
        "wsl_home",
        "wsl_pretty_name",
        "list_dir",
        "daemon_trace_state",
        "set_daemon_trace",
        "install_update",
        "pending_update_version",
        "desktop_notify",
        "clear_desktop_attention",
        "desktop_window_focused",
        "desktop_notification_permission",
        "request_desktop_notification_permission",
    ];
    tauri_build::try_build(
        tauri_build::Attributes::new()
            .app_manifest(tauri_build::AppManifest::new().commands(COMMANDS)),
    )
    .expect("tauri build");
}
