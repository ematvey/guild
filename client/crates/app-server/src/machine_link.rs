//! The machine link: the daemon's executor connection to the server
//! (spec 2026-09-18 agent-loop unification §3.1). One WS per workspace,
//! registered as the machine's executor slot. The durable workflow
//! dispatches client tools to this socket; the daemon executes them with
//! the builtin registry and returns the result over the same socket.
//!
//! Lifecycle: the link config (server + token + machine identity) rides a
//! watch channel; login, pair, `machine.identify`, and sign-out publish
//! config changes and the task reconnects. Identity persists in
//! `token.json`, so the machine stays executable across daemon restarts —
//! including with no GUI open.

use crate::cloud::{CloudClient, CloudError};
use crate::jsonrpc_loop::Shared;
use crate::machine_frames::{classify_server_frame, ServerFrame};
use crate::machine_meta::{hostname_label, machine_meta, MachineMeta};
use crate::session_store;
use crate::sync::LockExt;
use futures::{SinkExt, StreamExt};
use protocol::ws::WsClientMsg;
use serde::Deserialize;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;
use tokio::sync::watch;
use tokio_tungstenite::tungstenite::Message as WsMessage;
use url::Url;

/// Heartbeat cadence and the dead-link verdict: the server pings every
/// socket ~15 s, so a link with no inbound frame for IDLE_SECS is a
/// half-open route (suspend, NAT expiry, Wi-Fi blip) on which no TCP error
/// will ever arrive: the session drops it and reconnects. Env-overridable
/// for tests.
// coherence:seam owner=@maintainer until=2027-01-31 reason="test hook shortens the heartbeat"
fn heartbeat_secs() -> u64 {
    std::env::var("GUILD_LINK_HEARTBEAT_SECS")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(15)
}

// coherence:seam owner=@maintainer until=2027-01-31 reason="test hook shortens the idle verdict"
fn idle_secs() -> u64 {
    std::env::var("GUILD_LINK_IDLE_SECS")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(45)
}

/// What the link needs right now; `None` = disconnected (no session or no
/// machine identity yet).
#[derive(Debug, Clone, PartialEq)]
pub struct MachineLinkConfig {
    pub base_url: String,
    pub token: String,
    pub machine_id: String,
    pub client_id: String,
    pub machine_name: String,
}

/// Builds the executor upgrade URL: the member socket URL
/// ([`crate::cloud::ws_url`]: ticket — single-use, minted per connect — and
/// client id) plus the machine identity and metadata, all values
/// percent-encoded by the url crate.
fn websocket_url(
    cfg: &MachineLinkConfig,
    meta: &MachineMeta,
    instance_id: uuid::Uuid,
    ticket: &str,
) -> Result<Url, CloudError> {
    let mut url = crate::cloud::ws_url(&cfg.base_url, ticket, &cfg.client_id)?;
    {
        let mut query = url.query_pairs_mut();
        query.append_pair("machine_id", &cfg.machine_id);
        query.append_pair("machine_name", &cfg.machine_name);
        if let Some(f) = &meta.fingerprint {
            query.append_pair("machine_fingerprint", f);
        }
        if let Some(o) = &meta.os {
            query.append_pair("machine_os", o);
        }
        if let Some(v) = &meta.os_version {
            query.append_pair("machine_os_version", v);
        }
        if let Some(v) = &meta.app_version {
            query.append_pair("machine_app_version", v);
        }
        query.append_pair("instance_id", &instance_id.to_string());
        query.append_pair("resume", "false");
    }
    Ok(url)
}

/// Tool work is owned by one executor connection and addressed by call ID.
#[derive(Default)]
struct ToolExecutions(std::collections::HashMap<String, tokio::task::JoinHandle<()>>);

impl ToolExecutions {
    fn spawn(&mut self, id: String, work: impl std::future::Future<Output = ()> + Send + 'static) {
        self.0.retain(|_, task| !task.is_finished());
        self.0.entry(id).or_insert_with(|| tokio::spawn(work));
    }

    fn cancel(&mut self, id: &str) {
        if let Some(task) = self.0.remove(id) {
            task.abort();
        }
    }

    async fn shutdown(&mut self) {
        for task in self.0.values() {
            task.abort();
        }
        for (_, task) in self.0.drain() {
            let _ = task.await;
        }
    }
}

impl Drop for ToolExecutions {
    fn drop(&mut self) {
        for task in self.0.values() {
            task.abort();
        }
    }
}

/// Runs one WS session until it drops; returns why.
#[derive(Debug)]
enum LinkEnd {
    Displaced,
    AuthRequired,
    Closed,
    Failed(String),
}

async fn ws_session(
    cfg: &MachineLinkConfig,
    meta: &MachineMeta,
    instance_id: uuid::Uuid,
    cfg_rx: &mut watch::Receiver<Option<MachineLinkConfig>>,
    shutdown_rx: &mut watch::Receiver<bool>,
) -> LinkEnd {
    let cloud = CloudClient {
        base_url: cfg.base_url.clone(),
        token: cfg.token.clone(),
    };
    let ticket = match tokio::select! {
        result = cloud.ws_ticket() => result,
        _ = cfg_rx.changed() => return LinkEnd::Closed,
        _ = shutdown_rx.changed() => return LinkEnd::Closed,
    } {
        Ok(t) => t,
        Err(CloudError::Unauthorized) => return LinkEnd::AuthRequired,
        Err(e) => return LinkEnd::Failed(format!("ticket mint failed: {e}")),
    };
    let url = match websocket_url(cfg, meta, instance_id, &ticket) {
        Ok(url) => url,
        Err(e) => return LinkEnd::Failed(e.to_string()),
    };
    let connected = tokio::select! {
        result = tokio::time::timeout(Duration::from_secs(30), tokio_tungstenite::connect_async(url.as_str())) => result,
        _ = cfg_rx.changed() => return LinkEnd::Closed,
        _ = shutdown_rx.changed() => return LinkEnd::Closed,
    };
    let (ws, _) = match connected {
        Ok(Ok(pair)) => pair,
        Ok(Err(e)) => return LinkEnd::Failed(format!("connect failed: {e}")),
        Err(_) => return LinkEnd::Failed("connect timed out after 30s".into()),
    };
    let (mut sink, mut stream) = ws.split();
    let (outbound_tx, mut outbound_rx) = tokio::sync::mpsc::unbounded_channel::<WsMessage>();

    let mut writer = tokio::spawn(async move {
        while let Some(msg) = outbound_rx.recv().await {
            if sink.send(msg).await.is_err() {
                break;
            }
        }
    });

    // Connect-time skills pull: converge the home skill scope to the
    // server's pinned installs — including "nothing pinned", which no
    // change push ever spells out (a dir copied in from another machine
    // with provenance but no pin must not live forever). Fire-and-forget:
    // a failed pull waits for the next change push or reconnect.
    let pull_cloud = cloud.clone();
    tokio::spawn(async move {
        match pull_skills(&pull_cloud).await {
            Ok(summary) => crate::trace!(
                "skills connect pull: updated={:?} removed={:?} failed={:?}",
                summary["updated"],
                summary["removed"],
                summary["failed"]
            ),
            Err(e) => crate::trace!("skills connect pull failed: {e}"),
        }
    });
    let mut executions = ToolExecutions::default();
    let mut last_inbound = tokio::time::Instant::now();
    let mut heartbeat = tokio::time::interval(Duration::from_secs(heartbeat_secs()));
    heartbeat.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let end = loop {
        tokio::select! {
            // Liveness: any inbound frame proves the route; silence past the
            // idle deadline means the link is half-open — drop and reconnect.
            _ = heartbeat.tick() => {
                if last_inbound.elapsed() >= Duration::from_secs(idle_secs()) {
                    break LinkEnd::Closed;
                }
                let _ = outbound_tx.send(WsMessage::Ping(Vec::new().into()));
            }
            // Config changed while connected: drop and reconnect.
            _ = cfg_rx.changed() => {
                break LinkEnd::Closed;
            }
            _ = shutdown_rx.changed() => {
                if *shutdown_rx.borrow() {
                    break LinkEnd::Closed;
                }
            }
            incoming = stream.next() => {
                let Some(msg) = incoming else { break LinkEnd::Closed };
                last_inbound = tokio::time::Instant::now();
                match msg {
                    Ok(WsMessage::Text(text)) => match classify_server_frame(&text) {
                        ServerFrame::ToolDispatch { chat_id, call_id, name, arguments, workdir } => {
                            // Execution rides a task: the reader keeps
                            // reading (and ponging) while a dispatch runs, so
                            // a tool slower than the server's pong deadline
                            // never tears the link down. Responses are
                            // matched by call_id/request_id on the server, so
                            // completion order is free to interleave.
                            let outbound = outbound_tx.clone();
                            let cloud = cloud.clone();
                            executions.spawn(call_id.clone(), async move {
                                let result = execute_client_tool(
                                    &name,
                                    &arguments,
                                    workdir.as_deref(),
                                    Some(&cloud),
                                )
                                .await;
                                let msg = WsClientMsg::ToolResult {
                                    chat_id,
                                    call_id,
                                    content: result.content,
                                    is_error: result.is_error,
                                    meta: result.meta,
                                    images: result.images,
                                };
                                let _ = outbound.send(WsMessage::Text(
                                    serde_json::to_string(&msg)
                                        .expect("client message serializes")
                                        .into(),
                                ));
                            });
                        }
                        ServerFrame::ToolCancel { call_id } => executions.cancel(&call_id),
                        ServerFrame::MachineRequest { request_id, op, payload } => {
                            let outbound = outbound_tx.clone();
                            let cloud = cloud.clone();
                            tokio::spawn(async move {
                                let result = if op == "skills.sync_v1" {
                                    sync_skills(&payload, &cloud).await
                                } else {
                                    machine_request_result(&op, &payload).await
                                };
                                let (ok, resp_payload, error) = match result {
                                    Ok(v) => (true, Some(v), None),
                                    Err(e) => (false, None, Some(e)),
                                };
                                let msg = WsClientMsg::MachineResponse {
                                    request_id,
                                    ok,
                                    payload: resp_payload,
                                    error,
                                };
                                let _ = outbound.send(WsMessage::Text(
                                    serde_json::to_string(&msg)
                                        .expect("client message serializes")
                                        .into(),
                                ));
                            });
                        }
                        ServerFrame::Displaced => break LinkEnd::Displaced,
                        ServerFrame::AuthRequired => break LinkEnd::AuthRequired,
                        ServerFrame::Error { message } => {
                            // The server sends Error for non-terminal
                            // conditions too (rejected ToolResult, feed
                            // resync, thread_list failure): the link stays
                            // up — terminal conditions close the socket
                            // anyway. One transient error must not tear the
                            // link down and leave in-flight results with an
                            // unknown outcome.
                            crate::trace!(
                                "machine link server error: {message}"
                            );
                        }
                        ServerFrame::Other => {} // display frames and unknown variants: not ours
                    },
                    Ok(WsMessage::Ping(payload)) => {
                        let _ = outbound_tx.send(WsMessage::Pong(payload));
                    }
                    Ok(WsMessage::Close(_)) | Err(_) => break LinkEnd::Closed,
                    Ok(_) => {} // binary/pong noise
                }
            }
        }
    };
    executions.shutdown().await;
    // Close cleanly, then let the writer drain: dropping the sender is what
    // unblocks `recv` — without it the writer (and this function) hang
    // whenever the loop broke while the socket was still healthy (config
    // change, shutdown) and the link never reconnects.
    let _ = outbound_tx.send(WsMessage::Close(None));
    drop(outbound_tx);
    // The drain writes into a socket that may already be dead: bound it, or
    // a wedged TCP write hangs the reconnect here forever. In-flight
    // dispatches hold sender clones, so the drain also carries results that
    // landed between the loop break and the close.
    let _ = tokio::time::timeout(Duration::from_secs(2), &mut writer).await;
    // A drain that timed out leaves the writer parked in sink.send on a
    // wedged route — abort it (dropping the sink closes the socket), or
    // every reconnect on such a route leaks one blocked task. Abort on an
    // already-finished writer is a no-op.
    writer.abort();
    end
}

/// Cap on `fs_list` entries: the folder browse is a user-driven paginated
/// view, never a bulk export — a huge directory (node_modules, /usr/lib)
/// answers its first entries with `truncated: true`.
const FS_LIST_MAX_ENTRIES: usize = 1000;

/// Fills each sync entry's bundle URL when the server omitted it: the
/// machine's own authenticated registry bundle endpoint — the same one
/// install_skill uses.
fn fill_sync_urls(payload: &mut serde_json::Value, base: &str) {
    if let Some(skills) = payload["skills"].as_array_mut() {
        for entry in skills {
            let missing = entry["url"]
                .as_str()
                .map(str::trim)
                .filter(|u| !u.is_empty())
                .is_none();
            let slug = entry["slug"].as_str().unwrap_or_default();
            let version = entry["version"].as_str().unwrap_or_default();
            // Only well-formed path segments reach the URL; an entry left
            // without one fails on its own in the sync.
            if missing && crate::registry_client::valid_slug(slug) && valid_version(version) {
                entry["url"] = serde_json::json!(format!(
                    "{base}/api/v1/registry/skill/{slug}/{version}/bundle"
                ));
            }
        }
    }
}

/// A registry version usable as one URL path segment: 1–64 ASCII
/// alphanumerics, `.`, `-`, `_` or `+`, and not a dot segment.
fn valid_version(version: &str) -> bool {
    !version.is_empty()
        && version.len() <= 64
        && !matches!(version, "." | "..")
        && version
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'-' | b'_' | b'+'))
}

/// One `skills.sync_v1` request over the link: fills in each entry's
/// bundle URL when the server omitted it, then converges the home skill
/// scope. The bearer-auth fetch path is the machine link's own cloud
/// client, the same one dispatched tools fetch artifacts with.
async fn sync_skills(
    payload: &serde_json::Value,
    cloud: &CloudClient,
) -> Result<serde_json::Value, String> {
    let mut payload = payload.clone();
    fill_sync_urls(&mut payload, cloud.base_url.trim_end_matches('/'));
    crate::skill_sync::sync(
        &payload,
        |url: String| {
            let cloud = cloud.clone();
            async move { crate::skill_sync::fetch_bundle(&cloud, &url).await }
        },
        &crate::fs_bridge::skills_home(),
    )
    .await
}

/// The connect-time skills pull (skill sync spec §4): the machine fetches
/// its user's desired install list over HTTP (`GET
/// /api/v1/skills/sync-payload`, user-token authed) and converges the home
/// skill scope — the same handler the server's `skills.sync_v1` push
/// drives, but machine-initiated so even a zero-pin user's stale copies
/// (a dir copied in from another machine) converge away at every link
/// connect. The server deliberately never pushes at connect — the WS
/// golden replay pins the machine-connect frame stream byte-exactly —
/// hence this pull.
async fn pull_skills(cloud: &CloudClient) -> Result<serde_json::Value, String> {
    pull_skills_at(cloud, &crate::fs_bridge::skills_home()).await
}

/// `pull_skills` with an explicit root — the test seam (the env-var root
/// races parallel tests).
async fn pull_skills_at(cloud: &CloudClient, root: &Path) -> Result<serde_json::Value, String> {
    let url = format!(
        "{}/api/v1/skills/sync-payload",
        cloud.base_url.trim_end_matches('/')
    );
    let resp = cloud
        .http_pub()
        .get(&url)
        .bearer_auth(&cloud.token)
        .send()
        .await
        .map_err(|e| format!("sync payload fetch failed: {e}"))?;
    let resp = CloudClient::check(resp)
        .await
        .map_err(|e| format!("sync payload fetch failed: {e}"))?;
    let payload: serde_json::Value = resp
        .json()
        .await
        .map_err(|e| format!("sync payload decode failed: {e}"))?;
    let mut payload = payload;
    fill_sync_urls(&mut payload, cloud.base_url.trim_end_matches('/'));
    crate::skill_sync::sync(
        &payload,
        |url: String| {
            let cloud = cloud.clone();
            async move { crate::skill_sync::fetch_bundle(&cloud, &url).await }
        },
        root,
    )
    .await
}

/// What this engine serves: the `machine_request` ops (`skills.sync_v1`,
/// `fs_home`, `fs_list`) and the raw file ops that ride `tool_dispatch`.
const CAPABILITIES: &[&str] = &[
    "skills.sync_v1",
    "fs_home",
    "fs_list",
    RAW_READ_OP,
    PROJECT_READ_OP,
    PROJECT_WRITE_OP,
    MACHINE_READ_TOOL,
    MACHINE_WRITE_TOOL,
    MACHINE_EDIT_TOOL,
    MACHINE_EXEC_TOOL,
    PROJECT_READ_TOOL,
    PROJECT_WRITE_TOOL,
    PROJECT_EDIT_TOOL,
    PROJECT_EXEC_TOOL,
    RAW_STAT_OP,
    RAW_FETCH_OP,
];

/// Control-plane ops the server sends over the executor socket: capability
/// discovery and the read-only directory browse behind the desktop's
/// remote folder picker (`fs_home`, `fs_list` on absolute paths).
async fn machine_request_result(
    op: &str,
    payload: &serde_json::Value,
) -> Result<serde_json::Value, String> {
    match op {
        "capabilities" => Ok(serde_json::json!({ "operations": CAPABILITIES })),
        "fs_home" => Ok(serde_json::json!({
            "home": crate::fs_bridge::home_dir().to_string_lossy()
        })),
        "fs_list" => {
            let path = payload["path"]
                .as_str()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .ok_or("missing path")?;
            crate::fs_bridge::check_unc_browse(path)?;
            if !Path::new(path).is_absolute() {
                return Err("path must be absolute".into());
            }
            let mut reader = tokio::fs::read_dir(path)
                .await
                .map_err(|e| format!("{path}: {e}"))?;
            let mut dirs: Vec<serde_json::Value> = Vec::new();
            let mut files: Vec<serde_json::Value> = Vec::new();
            let mut truncated = false;
            while let Some(entry) = reader
                .next_entry()
                .await
                .map_err(|e| format!("{path}: {e}"))?
            {
                if dirs.len() + files.len() >= FS_LIST_MAX_ENTRIES {
                    truncated = true;
                    break;
                }
                let name = entry.file_name().to_string_lossy().into_owned();
                let is_dir = entry.file_type().await.map(|t| t.is_dir()).unwrap_or(false);
                let item = serde_json::json!({ "name": name, "is_dir": is_dir });
                if is_dir {
                    dirs.push(item)
                } else {
                    files.push(item)
                }
            }
            dirs.sort_by(|a, b| a["name"].as_str().cmp(&b["name"].as_str()));
            files.sort_by(|a, b| a["name"].as_str().cmp(&b["name"].as_str()));
            dirs.extend(files);
            let mut result = serde_json::json!({ "entries": dirs });
            if truncated {
                result["truncated"] = serde_json::json!(true);
            }
            Ok(result)
        }
        other => Err(format!("unknown op {other:?}")),
    }
}

/// The builtin tool registry, built once per process (it is immutable).
fn builtin_registry() -> &'static guild_core::tools::ToolRegistry {
    static REGISTRY: std::sync::OnceLock<guild_core::tools::ToolRegistry> =
        std::sync::OnceLock::new();
    REGISTRY.get_or_init(guild_core::tools::ToolRegistry::builtins)
}

/// The outcome of one dispatched tool call, as the ToolResult frame
/// carries it.
struct ExecOutcome {
    content: String,
    is_error: bool,
    meta: Option<serde_json::Value>,
    images: Vec<String>,
}

/// The raw file ops behind the server's machine file adapter
/// (`apps/server/src/machines/dispatch.ts`). They ride `tool_dispatch`
/// like the model tools but are never declared to the model: the adapter
/// needs exact bytes and metadata, which the model-facing `read_file`
/// (paged, text-only, capped) cannot carry. Both take `{"path"}` scoped
/// like `read_file`; a failure's content is `{"code", "message"}`.
const RAW_READ_OP: &str = "fs.read_raw_v1";
const PROJECT_READ_OP: &str = "fs.read_project_v1";
const PROJECT_WRITE_OP: &str = "fs.write_project_v1";
const MACHINE_READ_TOOL: &str = "machine_read";
const MACHINE_WRITE_TOOL: &str = "machine_write";
const MACHINE_EDIT_TOOL: &str = "machine_edit";
const MACHINE_EXEC_TOOL: &str = "machine_exec";
const PROJECT_READ_TOOL: &str = "project_read";
const PROJECT_WRITE_TOOL: &str = "project_write";
const PROJECT_EDIT_TOOL: &str = "project_edit";
const PROJECT_EXEC_TOOL: &str = "project_exec";
const RAW_STAT_OP: &str = "fs.stat_v1";
const RAW_FETCH_OP: &str = "fs.fetch_v1";

fn is_valid_relative_project_path(path: &str) -> bool {
    !path.is_empty()
        && !Path::new(path).is_absolute()
        && !path.contains(':')
        && !path
            .split(['/', '\\'])
            .any(|part| part == ".." || part.is_empty())
}

async fn list_project_directory(
    dir: &Path,
    rel: &str,
) -> Result<serde_json::Value, serde_json::Value> {
    let invalid = |m: String| serde_json::json!({ "code": "invalid", "message": m });
    let trimmed = rel.trim();
    let target = if trimmed.is_empty() || trimmed == "." {
        dir.to_path_buf()
    } else {
        if !is_valid_relative_project_path(trimmed) {
            return Err(invalid("expected a relative Project directory path".into()));
        }
        guild_core::tools::resolve_scoped(dir, trimmed).map_err(|e| invalid(e.to_string()))?
    };
    let mut reader = tokio::fs::read_dir(&target)
        .await
        .map_err(|e| serde_json::json!({ "code": "not_found", "message": format!("{}: {e}", target.display()) }))?;
    let mut dirs: Vec<serde_json::Value> = Vec::new();
    let mut files: Vec<serde_json::Value> = Vec::new();
    let mut truncated = false;
    while let Some(entry) = reader
        .next_entry()
        .await
        .map_err(|e| serde_json::json!({ "code": "unknown", "message": format!("{}: {e}", target.display()) }))?
    {
        if dirs.len() + files.len() >= FS_LIST_MAX_ENTRIES {
            truncated = true;
            break;
        }
        let name = entry.file_name().to_string_lossy().into_owned();
        let is_dir = entry.file_type().await.map(|t| t.is_dir()).unwrap_or(false);
        let item = serde_json::json!({ "name": name, "is_dir": is_dir });
        if is_dir {
            dirs.push(item);
        } else {
            files.push(item);
        }
    }
    dirs.sort_by(|a, b| a["name"].as_str().cmp(&b["name"].as_str()));
    files.sort_by(|a, b| a["name"].as_str().cmp(&b["name"].as_str()));
    dirs.extend(files);
    let mut result = serde_json::json!({
        "path": if trimmed.is_empty() { "." } else { trimmed },
        "entries": dirs,
    });
    if truncated {
        result["truncated"] = serde_json::json!(true);
    }
    Ok(result)
}

async fn execute_paired_project_tool(
    name: &str,
    arguments: &str,
    workdir: Option<&str>,
) -> ExecOutcome {
    use base64::Engine as _;
    use guild_core::tools::fs::{read_raw, write_raw, RawFsError, MAX_RAW_READ_BYTES};
    let invalid = |m: String| serde_json::json!({ "code": "invalid", "message": m });

    let dir = match workdir {
        Some(d) => d,
        None => {
            return ExecOutcome {
                content: invalid(NO_WORKDIR.to_string()).to_string(),
                is_error: true,
                meta: None,
                images: Vec::new(),
            };
        }
    };
    let args: serde_json::Value = match serde_json::from_str(arguments) {
        Ok(v) => v,
        Err(e) => {
            return ExecOutcome {
                content: invalid(format!("invalid tool arguments: {e}")).to_string(),
                is_error: true,
                meta: None,
                images: Vec::new(),
            };
        }
    };

    if name == MACHINE_EXEC_TOOL || name == PROJECT_EXEC_TOOL {
        if args.get("command").and_then(|v| v.as_str()).is_none() {
            if let Some(list_dir) = args
                .get("list_dir")
                .or_else(|| args.get("discover_dir"))
                .and_then(|v| v.as_str())
            {
                let (value, is_error) = match list_project_directory(Path::new(dir), list_dir).await
                {
                    Ok(v) => (v, false),
                    Err(v) => (v, true),
                };
                return ExecOutcome {
                    content: value.to_string(),
                    is_error,
                    meta: None,
                    images: Vec::new(),
                };
            }
        }
        let exec_dir = match args
            .get("cwd")
            .or_else(|| args.get("subdir"))
            .and_then(|v| v.as_str())
            .map(str::trim)
            .filter(|s| !s.is_empty() && *s != ".")
        {
            Some(sub) => {
                if !is_valid_relative_project_path(sub) {
                    return ExecOutcome {
                        content: invalid(
                            "expected a relative Project directory path for cwd".into(),
                        )
                        .to_string(),
                        is_error: true,
                        meta: None,
                        images: Vec::new(),
                    };
                }
                match guild_core::tools::resolve_scoped(Path::new(dir), sub) {
                    Ok(p) => p,
                    Err(e) => {
                        return ExecOutcome {
                            content: invalid(e.to_string()).to_string(),
                            is_error: true,
                            meta: None,
                            images: Vec::new(),
                        };
                    }
                }
            }
            None => PathBuf::from(dir),
        };
        let mut shell_args = serde_json::Map::new();
        if let Some(cmd) = args.get("command") {
            shell_args.insert("command".into(), cmd.clone());
        }
        if let Some(timeout_ms) = args.get("timeout_ms") {
            shell_args.insert("timeout_ms".into(), timeout_ms.clone());
        }
        return match builtin_registry()
            .run("execute", &exec_dir, serde_json::Value::Object(shell_args))
            .await
        {
            Ok(out) => ExecOutcome {
                content: out.output_for_model,
                is_error: false,
                meta: out.meta,
                images: out.images,
            },
            Err(e) => ExecOutcome {
                content: e.to_string(),
                is_error: true,
                meta: None,
                images: Vec::new(),
            },
        };
    }

    let result: Result<serde_json::Value, serde_json::Value> = async {
        let path = args["path"]
            .as_str()
            .ok_or_else(|| invalid("missing path".into()))?;
        if !is_valid_relative_project_path(path) {
            return Err(invalid("expected a relative Project file path".into()));
        }
        match name {
            MACHINE_READ_TOOL | PROJECT_READ_TOOL => {
                let raw = read_raw(Path::new(dir), &[], path, MAX_RAW_READ_BYTES)
                    .await
                    .map_err(|e: RawFsError| e.to_json())?;
                let data_b64 = raw["data_b64"].as_str().unwrap_or_default();
                let bytes = base64::engine::general_purpose::STANDARD
                    .decode(data_b64)
                    .map_err(|e| invalid(format!("failed to decode bytes: {e}")))?;
                let size = bytes.len();
                let mtime_ms = raw["mtime_ms"].clone();
                if !bytes.contains(&0) {
                    if let Ok(text) = String::from_utf8(bytes) {
                        return Ok(serde_json::json!({
                            "path": path,
                            "size": size,
                            "mtime_ms": mtime_ms,
                            "encoding": "utf-8",
                            "content": text,
                        }));
                    }
                }
                Ok(serde_json::json!({
                    "path": path,
                    "size": size,
                    "mtime_ms": mtime_ms,
                    "encoding": "base64",
                    "content_base64": data_b64,
                }))
            }
            MACHINE_WRITE_TOOL | PROJECT_WRITE_TOOL => {
                let encoded = if let Some(b64) = args
                    .get("content_base64")
                    .or_else(|| args.get("data_b64"))
                    .and_then(|v| v.as_str())
                {
                    b64.to_string()
                } else if args.get("encoding").and_then(|v| v.as_str()) == Some("base64") {
                    args.get("content")
                        .and_then(|v| v.as_str())
                        .ok_or_else(|| invalid("missing base64 content".into()))?
                        .to_string()
                } else {
                    let content = args
                        .get("content")
                        .and_then(|v| v.as_str())
                        .ok_or_else(|| invalid("missing content or content_base64".into()))?;
                    guild_core::tools::fs::encode_bytes(content.as_bytes())
                };
                write_raw(Path::new(dir), path, &encoded)
                    .await
                    .map_err(|e: RawFsError| e.to_json())
            }
            MACHINE_EDIT_TOOL | PROJECT_EDIT_TOOL => {
                let old_text = args
                    .get("old_text")
                    .or_else(|| args.get("old_string"))
                    .and_then(|v| v.as_str())
                    .ok_or_else(|| invalid("missing old_text".into()))?;
                if old_text.is_empty() {
                    return Err(invalid("old_text must not be empty".into()));
                }
                let new_text = args
                    .get("new_text")
                    .or_else(|| args.get("new_string"))
                    .and_then(|v| v.as_str())
                    .ok_or_else(|| invalid("missing new_text".into()))?;
                let replace_all = args
                    .get("replace_all")
                    .and_then(|v| v.as_bool())
                    .unwrap_or(false);

                let raw = read_raw(Path::new(dir), &[], path, MAX_RAW_READ_BYTES)
                    .await
                    .map_err(|e: RawFsError| e.to_json())?;
                let data_b64 = raw["data_b64"].as_str().unwrap_or_default();
                let bytes = base64::engine::general_purpose::STANDARD
                    .decode(data_b64)
                    .map_err(|e| invalid(format!("failed to decode file bytes: {e}")))?;
                let original = String::from_utf8(bytes)
                    .map_err(|_| invalid(format!("{path}: cannot edit non-UTF-8 binary file")))?;

                let matches = original.matches(old_text).count();
                if matches == 0 {
                    return Err(serde_json::json!({
                        "code": "not_found",
                        "message": format!("old_text not found in {path}"),
                    }));
                }
                if matches > 1 && !replace_all {
                    return Err(serde_json::json!({
                        "code": "ambiguous",
                        "message": format!("old_text matched {matches} times in {path}; provide more surrounding context or set replace_all: true"),
                    }));
                }
                let updated = if replace_all {
                    original.replace(old_text, new_text)
                } else {
                    original.replacen(old_text, new_text, 1)
                };
                let encoded = guild_core::tools::fs::encode_bytes(updated.as_bytes());
                let written = write_raw(Path::new(dir), path, &encoded)
                    .await
                    .map_err(|e: RawFsError| e.to_json())?;
                Ok(serde_json::json!({
                    "path": path,
                    "replacements": if replace_all { matches } else { 1 },
                    "size": written["size"],
                }))
            }
            _ => Err(invalid(format!("unknown paired project tool {name}"))),
        }
    }
    .await;

    let (value, is_error) = match result {
        Ok(v) => (v, false),
        Err(v) => (v, true),
    };
    ExecOutcome {
        content: value.to_string(),
        is_error,
        meta: None,
        images: Vec::new(),
    }
}

const NO_WORKDIR: &str = "no workspace folder is set for this chat — pick a project with 'Choose project' in the composer";

/// The read roots of a dispatch: the workspace plus its discovered skill
/// dirs.
async fn read_roots(dir: &str) -> Result<Vec<PathBuf>, String> {
    let project = PathBuf::from(dir);
    tokio::task::spawn_blocking(move || crate::remote_context::skill_read_roots(&project))
        .await
        .map_err(|e| e.to_string())
}

async fn execute_raw_file_op(
    name: &str,
    arguments: &str,
    workdir: Option<&str>,
    cloud: Option<&CloudClient>,
) -> ExecOutcome {
    use guild_core::tools::fs::{read_raw, stat_raw, write_raw, RawFsError, MAX_RAW_READ_BYTES};
    let result: Result<serde_json::Value, serde_json::Value> = async {
        let invalid = |m: String| serde_json::json!({ "code": "invalid", "message": m });
        let dir = workdir.ok_or_else(|| invalid(NO_WORKDIR.to_string()))?;
        let args: serde_json::Value = serde_json::from_str(arguments)
            .map_err(|e| invalid(format!("invalid tool arguments: {e}")))?;
        let path = args["path"]
            .as_str()
            .ok_or_else(|| invalid("missing path".into()))?;
        // A write is scoped to the workspace alone; reads also reach the
        // skill dirs.
        let out = match name {
            RAW_FETCH_OP => {
                // The bytes never ride the socket: the server stores them as
                // a chat artifact and this engine pulls them with its own
                // session, then writes them here.
                let id = args["artifact_id"]
                    .as_str()
                    .ok_or_else(|| invalid("missing artifact_id".into()))?;
                let id = uuid::Uuid::parse_str(id)
                    .map_err(|_| invalid(format!("artifact_id is not a uuid: {id}")))?;
                let client =
                    cloud.ok_or_else(|| invalid("this engine has no cloud session".into()))?;
                let bytes = client
                    .fetch_tool_artifact(id)
                    .await
                    .map_err(|e| invalid(format!("artifact fetch failed: {e}")))?;
                // `write_raw` takes base64 so one function owns the scope and
                // size rules; the encode is local, the bytes stay in memory.
                let encoded = guild_core::tools::fs::encode_bytes(&bytes);
                write_raw(Path::new(dir), path, &encoded).await
            }
            PROJECT_READ_OP | PROJECT_WRITE_OP => {
                if path.is_empty()
                    || Path::new(path).is_absolute()
                    || path.contains(':')
                    || path
                        .split(['/', '\\'])
                        .any(|part| part == ".." || part.is_empty())
                {
                    return Err(invalid("expected a relative Project file path".into()));
                }
                if name == PROJECT_READ_OP {
                    read_raw(Path::new(dir), &[], path, 64 * 1024).await
                } else {
                    let content = args["content"]
                        .as_str()
                        .ok_or_else(|| invalid("missing content".into()))?;
                    if content.len() > 64 * 1024 || content.contains('\0') {
                        return Err(invalid("expected at most 64 KiB of text".into()));
                    }
                    let encoded = guild_core::tools::fs::encode_bytes(content.as_bytes());
                    write_raw(Path::new(dir), path, &encoded).await
                }
            }
            RAW_READ_OP => {
                let roots = read_roots(dir).await.map_err(invalid)?;
                read_raw(Path::new(dir), &roots, path, MAX_RAW_READ_BYTES).await
            }
            _ => {
                let roots = read_roots(dir).await.map_err(invalid)?;
                stat_raw(Path::new(dir), &roots, path).await
            }
        };
        out.map_err(|e: RawFsError| e.to_json())
    }
    .await;
    let (value, is_error) = match result {
        Ok(v) => (v, false),
        Err(v) => (v, true),
    };
    ExecOutcome {
        content: value.to_string(),
        is_error,
        meta: None,
        images: Vec::new(),
    }
}

/// Runs one builtin tool call in the dispatch's workspace folder.
async fn execute_client_tool(
    name: &str,
    arguments: &str,
    workdir: Option<&str>,
    cloud: Option<&CloudClient>,
) -> ExecOutcome {
    if matches!(
        name,
        MACHINE_READ_TOOL
            | MACHINE_WRITE_TOOL
            | MACHINE_EDIT_TOOL
            | MACHINE_EXEC_TOOL
            | PROJECT_READ_TOOL
            | PROJECT_WRITE_TOOL
            | PROJECT_EDIT_TOOL
            | PROJECT_EXEC_TOOL
    ) {
        return execute_paired_project_tool(name, arguments, workdir).await;
    }
    if matches!(
        name,
        RAW_READ_OP | PROJECT_READ_OP | PROJECT_WRITE_OP | RAW_STAT_OP | RAW_FETCH_OP
    ) {
        return execute_raw_file_op(name, arguments, workdir, cloud).await;
    }
    let result = async {
        let dir = workdir.ok_or_else(|| NO_WORKDIR.to_string())?;
        let args: serde_json::Value =
            serde_json::from_str(arguments).map_err(|e| format!("invalid tool arguments: {e}"))?;
        let custom_registry;
        let registry = if name == "read_file" {
            custom_registry =
                guild_core::tools::ToolRegistry::builtins_with_read_roots(read_roots(dir).await?);
            &custom_registry
        } else {
            builtin_registry()
        };
        registry
            .run(name, Path::new(dir), args)
            .await
            .map_err(|e| e.to_string())
    }
    .await;
    match result {
        Ok(out) => ExecOutcome {
            content: out.output_for_model,
            is_error: false,
            meta: out.meta,
            images: out.images,
        },
        Err(content) => ExecOutcome {
            content,
            is_error: true,
            meta: None,
            images: Vec::new(),
        },
    }
}

/// Installs the process-level rustls crypto provider (ring). The tree
/// enables both ring and aws-lc-rs, so rustls refuses to auto-select —
/// every WS connect (even plain ws://) panics without this. Idempotent.
pub fn ensure_crypto_provider() {
    let _ = rustls::crypto::ring::default_provider().install_default();
}

/// The link task: owns the machine's executor connection while this process
/// hosts the CLI socket. Config changes arrive on the watch channel (login,
/// pair, identify, sign-out — in-process transitions and the token.json
/// watcher alike); the task exits when the daemon shuts down, so a retired
/// socket host never leaves a link running.
pub async fn run(shared: Shared, mut cfg_rx: watch::Receiver<Option<MachineLinkConfig>>) {
    ensure_crypto_provider();
    let meta = machine_meta();
    let mut instance_id = uuid::Uuid::now_v7();
    let mut current: Option<MachineLinkConfig> = None;
    let mut shutdown_rx = shared.shutdown.subscribe();
    // Consecutive short-lived sessions; drives the reconnect backoff.
    let mut attempt: u32 = 0;
    loop {
        if *shutdown_rx.borrow_and_update() {
            return; // socket host retired: this process runs no link
        }
        // Block until a config exists.
        let cfg = loop {
            if let Some(c) = cfg_rx.borrow_and_update().clone() {
                if current.as_ref() != Some(&c) {
                    instance_id = uuid::Uuid::now_v7(); // new incarnation: no resume
                    current = Some(c.clone());
                }
                break c;
            }
            tokio::select! {
                r = cfg_rx.changed() => {
                    if r.is_err() {
                        return; // channel closed — daemon shutting down
                    }
                }
                _ = shutdown_rx.changed() => {
                    return; // watch moved at all — this host cycle is over
                }
            }
        };
        crate::trace!("machine-link connecting as {}", cfg.machine_id);
        let started = tokio::time::Instant::now();
        let end = ws_session(&cfg, &meta, instance_id, &mut cfg_rx, &mut shutdown_rx).await;
        if started.elapsed() >= STABLE_SESSION {
            attempt = 0;
        }
        match end {
            LinkEnd::Displaced => {
                crate::trace!("machine link ended: displaced");
                // A newer connection took the slot — often the same
                // install's GUI-embedded daemon. Retry after a long backoff:
                // the displacer may close (GUI quit), and a genuinely
                // competing instance just re-displaces us at a slow cadence.
                if wait_for_config_change_or_backoff(&mut cfg_rx, &cfg, 300, &mut shutdown_rx).await
                {
                    return;
                }
            }
            LinkEnd::AuthRequired => {
                crate::trace!("machine link ended: auth_required");
                // The session token was rejected — could be a transient
                // 401 during a server deploy just as well as a revoked
                // token. Retry on a slow cadence; a real sign-out republishes
                // `None` and the outer loop parks anyway.
                if wait_for_config_change_or_backoff(&mut cfg_rx, &cfg, 60, &mut shutdown_rx).await
                {
                    return;
                }
            }
            // Clean close (config change, the server dropping us, daemon
            // shutdown) or a failed connect: back off with jitter, then
            // reconnect unless the host was retired.
            LinkEnd::Closed | LinkEnd::Failed(_) => {
                if let LinkEnd::Failed(reason) = &end {
                    crate::trace!("machine link: {reason}");
                } else {
                    crate::trace!("machine link ended: closed");
                }
                let delay = reconnect_delay(attempt, jitter_unit());
                attempt = attempt.saturating_add(1);
                if shutdown_backoff(&mut shutdown_rx, delay).await {
                    return;
                }
            }
        }
    }
}

/// First reconnect backoff ceiling; doubles per consecutive short session.
const RECONNECT_BASE: Duration = Duration::from_secs(1);
/// Upper bound of the reconnect backoff ceiling.
const RECONNECT_CAP: Duration = Duration::from_secs(60);
/// A session that stayed up this long resets the backoff.
const STABLE_SESSION: Duration = Duration::from_secs(60);

/// Exponential backoff with full jitter: a uniform pick (`unit` in [0, 1))
/// from zero up to `min(RECONNECT_CAP, RECONNECT_BASE * 2^attempt)`. Full
/// jitter spreads a fleet's reconnects after a server restart.
fn reconnect_delay(attempt: u32, unit: f64) -> Duration {
    let ceiling = RECONNECT_BASE
        .checked_mul(1u32.checked_shl(attempt.min(16)).unwrap_or(u32::MAX))
        .unwrap_or(RECONNECT_CAP)
        .min(RECONNECT_CAP);
    ceiling.mul_f64(unit.clamp(0.0, 1.0))
}

/// A uniform sample in [0, 1) from the OS-seeded v4 UUID generator.
fn jitter_unit() -> f64 {
    (uuid::Uuid::new_v4().as_u128() >> 75) as f64 / (1u64 << 53) as f64
}

/// Shutdown-aware sleep: true when the daemon's host cycle ended — the
/// shutdown watch moved at all (retirement flips it true; a reclaiming host
/// relatches it false afterwards) or its sender went away. The caller must
/// stop relinking: a link that outlives its host cycle would double-link
/// against the next cycle's.
async fn shutdown_backoff(shutdown_rx: &mut watch::Receiver<bool>, delay: Duration) -> bool {
    tokio::select! {
        _ = tokio::time::sleep(delay) => false,
        _ = shutdown_rx.changed() => true,
    }
}

/// The link registry: one config channel per live workspace. Every auth
/// transition publishes per-workspace configs through it; the supervisor
/// spawns one link task per channel, and a channel closing tears the
/// task's link down.
#[derive(Clone)]
pub struct LinkRegistry {
    channels: Arc<std::sync::Mutex<std::collections::HashMap<String, ChannelEntry>>>,
    /// Spawn requests for the current host cycle's supervisor: a key whose
    /// channel gained a config (new or reseeded link). Dedup is the
    /// supervisor's job. [`LinkRegistry::spawn_feed`] replaces the sender
    /// once per host cycle; with no supervisor running, sends are dropped.
    spawns: Arc<std::sync::Mutex<tokio::sync::mpsc::UnboundedSender<String>>>,
}

/// One workspace's config channel. The keepalive receiver stays alive for
/// the channel's whole life: a watch channel with zero receivers closes —
/// sends fail and later subscribers would see stale values forever.
struct ChannelEntry {
    tx: watch::Sender<Option<MachineLinkConfig>>,
    _keepalive: watch::Receiver<Option<MachineLinkConfig>>,
}

impl Default for LinkRegistry {
    fn default() -> Self {
        Self::new()
    }
}

impl LinkRegistry {
    /// An empty registry with no supervisor attached.
    pub fn new() -> Self {
        let (tx, _) = tokio::sync::mpsc::unbounded_channel();
        Self {
            channels: Default::default(),
            spawns: Arc::new(std::sync::Mutex::new(tx)),
        }
    }

    /// Opens a fresh spawn feed for one host cycle's supervisor and makes
    /// it the target of every later publish. The feed starts seeded with
    /// every key that already holds a config, so the new supervisor links
    /// them without waiting for the next publish. The previous feed's
    /// sender is dropped, which ends a supervisor still reading it.
    pub fn spawn_feed(&self) -> tokio::sync::mpsc::UnboundedReceiver<String> {
        let (tx, rx) = tokio::sync::mpsc::unbounded_channel();
        let channels = self.channels.guard();
        for (key, entry) in channels.iter() {
            if entry.tx.borrow().is_some() {
                let _ = tx.send(key.clone());
            }
        }
        *self.spawns.guard() = tx;
        rx
    }

    /// Publishes one workspace's link config, creating the channel on first
    /// publish. Sends unconditionally (the link task dedups configs
    /// itself); `Some` also queues a spawn request for the supervisor;
    /// `None` parks the link task (it reconnects when a config returns).
    pub fn publish(&self, base_url: &str, cfg: Option<MachineLinkConfig>) {
        let key = session_store::normalize_base(base_url);
        let tx = {
            let mut map = self.channels.guard();
            map.entry(key.clone())
                .or_insert_with(|| {
                    let (tx, rx) = watch::channel(None);
                    ChannelEntry { tx, _keepalive: rx }
                })
                .tx
                .clone()
        };
        let _ = tx.send(cfg);
        if tx.borrow().is_some() {
            let _ = self.spawns.guard().send(key);
        }
    }

    /// The config a workspace's channel currently holds (the watcher's
    /// file-noise dedup compares against this).
    pub fn current(&self, base_url: &str) -> Option<MachineLinkConfig> {
        let key = session_store::normalize_base(base_url);
        self.channels
            .guard()
            .get(&key)
            .map(|e| e.tx.borrow().clone())
            .unwrap_or(None)
    }

    /// Tears one workspace's link down: a `None` publish (an in-flight
    /// reconnect stops) followed by removing the channel — the closed
    /// channel makes a parked link task exit.
    pub fn drop_link(&self, base_url: &str) {
        let key = session_store::normalize_base(base_url);
        let sender = self.channels.guard().remove(&key);
        if let Some(entry) = sender {
            let _ = entry.tx.send(None);
        }
    }

    /// Subscribes to one workspace's config channel, creating the channel
    /// when absent (tests, and callers that need a receiver before any
    /// publish).
    pub fn subscribe_or_create(
        &self,
        base_url: &str,
    ) -> watch::Receiver<Option<MachineLinkConfig>> {
        let key = session_store::normalize_base(base_url);
        let tx = {
            let mut map = self.channels.guard();
            map.entry(key)
                .or_insert_with(|| {
                    let (tx, rx) = watch::channel(None);
                    ChannelEntry { tx, _keepalive: rx }
                })
                .tx
                .clone()
        };
        tx.subscribe()
    }

    /// Subscribes to one workspace's config channel (the supervisor hands
    /// the receiver to a fresh link task).
    pub fn subscribe(&self, base_url: &str) -> Option<watch::Receiver<Option<MachineLinkConfig>>> {
        let key = session_store::normalize_base(base_url);
        self.channels.guard().get(&key).map(|e| e.tx.subscribe())
    }
}

/// How often the supervisor checks that every key still has a running
/// link task. A task that ends for any reason (a wedged runtime, a panic,
/// a dropped socket) leaves the machine offline; without this tick nothing
/// would ever restart it, because the registry only wakes on a config
/// change.
const LINK_WATCHDOG: Duration = Duration::from_secs(30);

/// The link supervisor: spawns one [`run`] task per registry entry and
/// follows the registry's spawn feed ([`LinkRegistry::spawn_feed`]). Lives
/// exactly one host cycle (the caller aborts its handle at teardown — the
/// JoinSet aborts every child link task with it). The spawn feed may repeat a key: a key whose task
/// is still running is skipped, a key whose task ended is respawned, so a
/// dead link heals on the next publish and on the watchdog tick.
pub async fn run_link_supervisor(
    shared: Shared,
    mut rx: tokio::sync::mpsc::UnboundedReceiver<String>,
) {
    let mut live: std::collections::HashMap<String, tokio::task::AbortHandle> =
        std::collections::HashMap::new();
    let mut set = tokio::task::JoinSet::new();
    let mut watchdog = tokio::time::interval(LINK_WATCHDOG);
    watchdog.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    loop {
        tokio::select! {
            request = rx.recv() => {
                let Some(base) = request else { return }; // spawn feed closed
                spawn_if_dead(&shared, &mut set, &mut live, &base);
            }
            _ = watchdog.tick() => {
                // Reap finished tasks so the JoinSet does not grow, then
                // restart every key that has a config but no running link.
                while set.try_join_next().is_some() {}
                let dead: Vec<String> = live
                    .iter()
                    .filter(|(_, handle)| handle.is_finished())
                    .map(|(base, _)| base.clone())
                    .collect();
                for base in dead {
                    spawn_if_dead(&shared, &mut set, &mut live, &base);
                }
            }
        }
    }
}

/// Spawns one link task for `base` unless its previous task is still
/// running. A key with no published config is left alone: the task would
/// park on the channel until a config arrives.
fn spawn_if_dead(
    shared: &Shared,
    set: &mut tokio::task::JoinSet<()>,
    live: &mut std::collections::HashMap<String, tokio::task::AbortHandle>,
    base: &str,
) {
    if live.get(base).is_some_and(|handle| !handle.is_finished()) {
        return;
    }
    match shared.links.subscribe(base) {
        // The JoinSet aborts children on drop, so a host cycle tears the
        // links down with the supervisor.
        Some(cfg_rx) => {
            live.insert(base.to_string(), set.spawn(run(shared.clone(), cfg_rx)));
        }
        // The workspace's channel was dropped (sign-out): forget the key.
        None => {
            live.remove(base);
        }
    }
}

/// Waits for the link config to actually change, but no longer than
/// `backoff_secs`: a stale config still retries once the backoff elapses,
/// so neither displacement nor a transient auth failure can park the
/// executor link permanently. A sign-out (`None`) breaks out immediately
/// and the outer loop parks. Returns true when the daemon shut down — the
/// link must not relink behind a retired socket host.
async fn wait_for_config_change_or_backoff(
    cfg_rx: &mut watch::Receiver<Option<MachineLinkConfig>>,
    current: &MachineLinkConfig,
    backoff_secs: u64,
    shutdown_rx: &mut watch::Receiver<bool>,
) -> bool {
    cfg_rx.borrow_and_update();
    let end = tokio::select! {
        _ = tokio::time::sleep(Duration::from_secs(backoff_secs)) => false,
        r = cfg_rx.changed() => r.is_err(), // channel closed — daemon gone
        _ = shutdown_rx.changed() => true,  // host cycle over (true or relatched)
    };
    if end {
        return true;
    }
    if *shutdown_rx.borrow() {
        return true;
    }
    let published = cfg_rx.borrow().clone();
    match published {
        Some(c) if c != *current => false, // new config: outer loop reconnects with it
        // Same config or signed out: park briefly, then let the outer loop
        // decide (it re-checks shutdown before relinking).
        _ => shutdown_backoff(shutdown_rx, Duration::from_secs(1)).await,
    }
}

/// The link config the persisted session implies, if any: a store carrying
/// the machine identity (machine_id + client_id — the identify step persists
/// both) yields a config; a store without identity parks the link, and a
/// missing store is a signed-out session.
pub fn config_from_store(path: &Path) -> Option<MachineLinkConfig> {
    config_from_stored(session_store::load(path)?)
}

/// The link config one stored session implies (None without the machine
/// identity).
fn config_from_stored(stored: session_store::StoredSession) -> Option<MachineLinkConfig> {
    Some(MachineLinkConfig {
        base_url: stored.base_url,
        token: stored.token,
        machine_id: stored.machine_id?,
        client_id: stored.client_id?,
        machine_name: stored.machine_name.unwrap_or_else(hostname_label),
    })
}

/// Store-change signature: existence + mtime + length. token.json changes
/// only on auth transitions, so polling this every second is cheap.
fn store_sig(path: &Path) -> Option<(std::time::SystemTime, u64)> {
    let meta = std::fs::metadata(path).ok()?;
    Some((meta.modified().ok()?, meta.len()))
}

/// Watches token.json for auth transitions performed by ANOTHER process
/// (the GUI while a unit daemon owns the link, or a CLI verb): on every
/// change the active session is re-adopted (the token file is the ACTIVE
/// session's mirror) and its link config — or `None` for a sign-out — is
/// published onto that workspace's registry channel, unless it already
/// holds that exact config (in-process transitions publish it themselves).
/// Runs in the daemon process, so both GUI-hosted and unit-hosted daemons
/// self-heal regardless of who performed the auth action. Exits on daemon
/// shutdown.
pub async fn watch_token_store(
    path: PathBuf,
    session: Arc<std::sync::Mutex<crate::jsonrpc_loop::EngineState>>,
    links: LinkRegistry,
    mut shutdown_rx: watch::Receiver<bool>,
    poll: Duration,
) {
    // Outer None = first poll pending (the task body starts lazily, so the
    // store may already exist when the first poll runs — it must still be
    // reloaded and deduped against the channel).
    let mut last_sig: Option<Option<(std::time::SystemTime, u64)>> = None;
    loop {
        tokio::time::sleep(poll).await;
        if *shutdown_rx.borrow_and_update() {
            return;
        }
        // Store I/O runs on the blocking pool, never under the session lock.
        let read_path = path.clone();
        let Ok(sig) = tokio::task::spawn_blocking(move || store_sig(&read_path)).await else {
            continue;
        };
        let sig = Some(sig);
        if sig == last_sig {
            continue;
        }
        last_sig = sig;
        let read_path = path.clone();
        let Ok(stored) = tokio::task::spawn_blocking(move || session_store::load(&read_path)).await
        else {
            continue;
        };
        // Lock order: the session, then the link registry — the same order
        // every auth transition takes.
        {
            // The in-memory session follows the store too: the daemon built
            // its engine state's auth at boot, and the unit's CLI verbs
            // (session.info, registry.*) read it — a re-pair must not leave
            // stale auth. Memory-only: no persist, and the link send below
            // keeps its dedup.
            let mut s = session.guard();
            match stored {
                Some(stored) => {
                    let cfg = config_from_stored(stored.clone());
                    s.auth.adopt_stored(&stored);
                    // The mtime/length signature already filtered repeated
                    // polls; publish only when the implied config changed.
                    if links.current(&stored.base_url) != cfg {
                        links.publish(&stored.base_url, cfg);
                    }
                }
                None => {
                    // The active session's mirror vanished (external
                    // sign-out): drop that workspace's link; the store
                    // file is the source and it no longer holds it.
                    let dropped = s.auth.active_base().map(str::to_owned);
                    s.auth.adopt_cleared_active();
                    if let Some(base) = dropped {
                        links.drop_link(&base);
                    }
                }
            }
        }
    }
}

/// Reads the machine identity the webview reported, generating the stable
/// client id on first identify.
pub fn adopt_identity(
    stored: &mut session_store::StoredSession,
    machine_id: &str,
) -> MachineLinkConfig {
    stored.machine_id = Some(machine_id.to_string());
    let client_id = stored
        .client_id
        .get_or_insert_with(|| uuid::Uuid::now_v7().to_string());
    let machine_name = stored.machine_name.get_or_insert_with(hostname_label);
    MachineLinkConfig {
        base_url: stored.base_url.clone(),
        token: stored.token.clone(),
        machine_id: machine_id.to_string(),
        client_id: client_id.clone(),
        machine_name: machine_name.clone(),
    }
}

/// The wire shape of the daemon's `machine.identify` params.
#[derive(Deserialize)]
pub struct IdentifyParams {
    pub machine_id: String,
}

#[cfg(test)]
mod tests {
    use super::*;
    use uuid::Uuid;

    #[cfg(unix)]
    #[tokio::test]
    async fn tool_cancel_and_disconnect_stop_shell_descendants() {
        for disconnect in [false, true] {
            let dir = std::env::temp_dir().join(format!("guild-cancel-{}", uuid::Uuid::now_v7()));
            std::fs::create_dir_all(&dir).unwrap();
            let started = dir.join("started");
            let survived = dir.join("survived");
            let workdir = dir.to_str().unwrap().to_owned();
            let args = serde_json::json!({
                "command": "touch started; sleep 0.4; touch survived",
                "timeout_ms": 30_000
            })
            .to_string();
            let mut executions = ToolExecutions::default();
            executions.spawn("call-1".into(), async move {
                let _ = execute_client_tool("execute", &args, Some(&workdir), None).await;
            });
            tokio::time::timeout(Duration::from_secs(5), async {
                while !started.exists() {
                    tokio::time::sleep(Duration::from_millis(10)).await;
                }
            })
            .await
            .expect("shell did not start");
            if disconnect {
                executions.shutdown().await;
            } else {
                executions.cancel("unrelated");
                executions.cancel("call-1");
                executions.cancel("call-1");
            }
            tokio::time::sleep(Duration::from_millis(600)).await;
            assert!(!survived.exists(), "shell descendant survived cancellation");
            std::fs::remove_dir_all(dir).unwrap();
        }
        assert!(
            matches!(classify_server_frame(r#"{"type":"tool_cancel","call_id":"call-1"}"#), ServerFrame::ToolCancel { call_id } if call_id == "call-1")
        );
    }

    fn cfg() -> MachineLinkConfig {
        MachineLinkConfig {
            base_url: "http://localhost:18080".into(),
            token: "tok".into(),
            machine_id: "machine-1".into(),
            client_id: "client-1".into(),
            machine_name: "box".into(),
        }
    }

    /// The machine link against a hand-rolled mock hub: the hub mints a
    /// ticket, upgrades the machine socket, relays `machine_request` frames
    /// (capabilities, skills sync) to the connected machine and returns its
    /// `machine_response` frames, and serves the authenticated bundle
    /// endpoint the sync downloads from. The hub's own routing and
    /// displacement semantics are server-side behavior, owned and tested
    /// there.
    #[tokio::test]
    async fn machine_requests_roundtrip_on_mock_hub_socket() {
        ensure_crypto_provider();
        use futures::{SinkExt, StreamExt};
        let (req_tx, req_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
        let (resp_tx, mut resp_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
        let req_rx = Arc::new(std::sync::Mutex::new(Some(req_rx)));
        let resp_tx = Arc::new(std::sync::Mutex::new(Some(resp_tx)));
        let temp = temp_scoped_dir("remote-context-socket");
        let bundle_src = temp.join("bundle-src/demo-skill");
        std::fs::create_dir_all(&bundle_src).unwrap();
        std::fs::write(
            bundle_src.join("SKILL.md"),
            "---\nname: demo-skill\ndescription: t\n---\nSYNCED-BODY",
        )
        .unwrap();
        let (bundle_bytes, _) = guild_core::registry::pack_skill(&bundle_src, "v2").unwrap();
        let bundle_sha = {
            use sha2::{Digest as _, Sha256};
            hex::encode(Sha256::digest(&bundle_bytes))
        };
        let sync_bundle = Arc::new(std::sync::Mutex::new(bundle_bytes.clone()));
        // The skills sync dispatch arm targets the machine user's home; the
        // test redirects it (env-overridable, same pattern as the heartbeat
        // cadence) so the machine's real ~/.agents is never touched.
        let skills_home = temp.join("skills-home");
        std::env::set_var("GUILD_SKILLS_ROOT", &skills_home);
        let app = axum::Router::new()
            .route(
                "/api/v1/ws/ticket",
                axum::routing::post(|| async {
                    axum::Json(serde_json::json!({"ticket":"fixture"}))
                }),
            )
            .route("/api/v1/registry/skill/{slug}/{version}/bundle", {
                let sync_bundle = sync_bundle.clone();
                axum::routing::get(
                    move |headers: axum::http::HeaderMap,
                          axum::extract::Path((slug, version)): axum::extract::Path<(
                        String,
                        String,
                    )>| async move {
                        if headers
                            .get(axum::http::header::AUTHORIZATION)
                            .and_then(|v| v.to_str().ok())
                            != Some("Bearer tok")
                        {
                            return (axum::http::StatusCode::UNAUTHORIZED, Vec::new());
                        }
                        if slug != "demo-skill" || version != "v2" {
                            return (axum::http::StatusCode::NOT_FOUND, Vec::new());
                        }
                        (axum::http::StatusCode::OK, sync_bundle.guard().clone())
                    },
                )
            })
            .route(
                "/api/v1/ws",
                axum::routing::get(move |ws: axum::extract::ws::WebSocketUpgrade| {
                    let req_rx = req_rx.clone();
                    let resp_tx = resp_tx.clone();
                    async move {
                        ws.on_upgrade(move |socket| async move {
                            let mut req_rx = req_rx.guard().take().expect("one machine connection");
                            let resp_tx = resp_tx.guard().take().unwrap();
                            let (mut tx, mut rx) = socket.split();
                            // The machine identifies itself in the URL query;
                            // the link sends nothing until it must answer —
                            // relay requests immediately, ignore pings.
                            loop {
                                tokio::select! {
                                    request = req_rx.recv() => match request {
                                        Some(text) => {
                                            if tx
                                                .send(axum::extract::ws::Message::text(text))
                                                .await
                                                .is_err()
                                            {
                                                return;
                                            }
                                        }
                                        None => return,
                                    },
                                    incoming = rx.next() => match incoming {
                                        Some(Ok(axum::extract::ws::Message::Text(text))) => {
                                            let _ = resp_tx.send(text.to_string());
                                        }
                                        Some(Ok(_)) => {} // pings and pongs
                                        _ => return,
                                    },
                                }
                            }
                        })
                    }
                }),
            );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base_url = format!("http://{}", listener.local_addr().unwrap());
        let server = tokio::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });
        let config = MachineLinkConfig {
            base_url: base_url.clone(),
            machine_id: Uuid::now_v7().to_string(),
            ..cfg()
        };
        let (_config_tx, mut config_rx) = watch::channel(Some(config.clone()));
        let (stop_tx, mut stop_rx) = watch::channel(false);
        let session = tokio::spawn(async move {
            ws_session(
                &config,
                &MachineMeta::default(),
                Uuid::now_v7(),
                &mut config_rx,
                &mut stop_rx,
            )
            .await
        });
        let root = temp.join("bound");
        let child = root.join("child");
        std::fs::create_dir_all(child.join(".agents/skills/socket-demo")).unwrap();
        std::fs::write(root.join(".git"), "gitdir: fixture").unwrap();
        std::fs::write(root.join("AGENTS.md"), "SOCKET-ROOT").unwrap();
        std::fs::write(child.join("AGENTS.override.md"), "SOCKET-CHILD").unwrap();
        std::fs::write(
            child.join(".agents/skills/socket-demo/SKILL.md"),
            "---\nname: socket-demo\ndescription: remote\n---\nSOCKET-SKILL",
        )
        .unwrap();
        std::fs::write(temp.join("AGENTS.md"), "OUTSIDE-PROJECT").unwrap();
        let ancestor_skill = root.join(".agents/skills/ancestor/SKILL.md");
        std::fs::create_dir_all(ancestor_skill.parent().unwrap()).unwrap();
        std::fs::write(
            &ancestor_skill,
            "---\nname: ancestor\n---\nREAD-ONLY-ANCESTOR",
        )
        .unwrap();
        let caps = hub_request(
            &req_tx,
            &mut resp_rx,
            "caps",
            "capabilities",
            serde_json::json!({}),
        )
        .await
        .unwrap();
        assert!(caps["operations"]
            .as_array()
            .unwrap()
            .iter()
            .any(|v| v == RAW_READ_OP));
        // A discovered skill dir outside the workspace is readable.
        let read = execute_client_tool(
            "read_file",
            &serde_json::json!({"path": ancestor_skill}).to_string(),
            Some(&child.to_string_lossy()),
            None,
        )
        .await;
        assert!(!read.is_error);
        assert!(read.content.contains("READ-ONLY-ANCESTOR"));
        let write = execute_client_tool(
            "write_file",
            &serde_json::json!({"path": ancestor_skill, "content":"overwrite"}).to_string(),
            Some(&child.to_string_lossy()),
            None,
        )
        .await;
        assert!(write.is_error);
        let outside = execute_client_tool(
            "read_file",
            &serde_json::json!({"path": temp.join("AGENTS.md")}).to_string(),
            Some(&child.to_string_lossy()),
            None,
        )
        .await;
        assert!(outside.is_error);

        // Skills sync: the machine downloads the payload's bundle URL with
        // its own bearer credentials, converges the home skill scope, and
        // reports the result.
        let synced = hub_request(
            &req_tx,
            &mut resp_rx,
            "sync",
            "skills.sync_v1",
            serde_json::json!({"skills": [
                {"slug": "demo-skill", "version": "v2", "bundle_sha256": bundle_sha,
                 "url": format!("{}/api/v1/registry/skill/demo-skill/v2/bundle", base_url.clone())}
            ]}),
        )
        .await
        .unwrap();
        assert_eq!(synced["updated"], serde_json::json!(["demo-skill"]));
        let skill_dir = skills_home.join(".agents/skills/demo-skill");
        let skill_md = std::fs::read_to_string(skill_dir.join("SKILL.md")).unwrap();
        assert!(skill_md.contains("SYNCED-BODY"));
        assert!(
            skill_dir.join("agents/guild.yaml").exists(),
            "installed dir carries the provenance sidecar"
        );
        // A hash mismatch fails only that entry: the op still succeeds and
        // the summary carries the failed slug in `failed`.
        let bad_sha = hub_request(
            &req_tx,
            &mut resp_rx,
            "sync-bad",
            "skills.sync_v1",
            serde_json::json!({"skills": [
                {"slug": "demo-skill", "version": "v2", "bundle_sha256": "00",
                 "url": format!("{}/api/v1/registry/skill/demo-skill/v2/bundle", base_url)}
            ]}),
        )
        .await
        .unwrap();
        let failed = bad_sha["failed"].as_array().unwrap();
        assert_eq!(failed.len(), 1, "got {bad_sha}");
        assert_eq!(failed[0]["slug"], "demo-skill");
        assert!(failed[0]["error"]
            .as_str()
            .is_some_and(|e| e.contains("sha256 mismatch")));
        stop_tx.send(true).unwrap();
        tokio::time::timeout(Duration::from_secs(5), session)
            .await
            .unwrap()
            .unwrap();
        server.abort();
        std::env::remove_var("GUILD_SKILLS_ROOT");
        std::fs::remove_dir_all(temp).unwrap();
    }

    /// The connect-time skills pull end-to-end against a mock server: the
    /// payload endpoint serves the desired install list, the machine
    /// materializes the pinned bundle (provenance sidecar included), sweeps
    /// a stale provenance-carrying dir the list omits, and leaves plain
    /// user dirs alone — the converge that keeps physically copied skill
    /// dirs in step with the server's pins at every link connect, then the
    /// empty-payload pull that converges a zero-pin user to nothing.
    #[tokio::test]
    async fn connect_pull_converges_home_scope_to_pins() {
        let temp = temp_scoped_dir("connect-pull");
        let bundle_src = temp.join("bundle-src/demo-skill");
        std::fs::create_dir_all(&bundle_src).unwrap();
        std::fs::write(
            bundle_src.join("SKILL.md"),
            "---\nname: demo-skill\ndescription: t\n---\nPULLED-BODY",
        )
        .unwrap();
        let (bundle_bytes, _) = guild_core::registry::pack_skill(&bundle_src, "v2").unwrap();
        let bundle_sha = {
            use sha2::{Digest as _, Sha256};
            hex::encode(Sha256::digest(&bundle_bytes))
        };

        let skills_home = temp.join("skills-home");
        let stale = skills_home.join(".agents/skills/stale-skill");
        std::fs::create_dir_all(&stale).unwrap();
        std::fs::write(stale.join("SKILL.md"), "old").unwrap();
        crate::registry_client::write_sidecar(
            &stale,
            &crate::registry_client::SkillProvenance {
                source: "registry".into(),
                slug: "stale-skill".into(),
                ..Default::default()
            },
        )
        .unwrap();
        let user_dir = skills_home.join(".agents/skills/user-skill");
        std::fs::create_dir_all(&user_dir).unwrap();
        std::fs::write(user_dir.join("SKILL.md"), "mine").unwrap();

        // The payload flips to empty mid-test (the uninstall converge).
        let payload = Arc::new(std::sync::Mutex::new(serde_json::json!({"skills": [
            {"slug": "demo-skill", "version": "v2", "bundle_sha256": bundle_sha}
        ]})));
        let bundle = Arc::new(std::sync::Mutex::new(bundle_bytes));
        let payload_route = payload.clone();
        let bundle_route = bundle.clone();
        let app = axum::Router::new()
            .route(
                "/api/v1/skills/sync-payload",
                axum::routing::get(move |headers: axum::http::HeaderMap| {
                    let payload = payload_route.guard().clone();
                    async move {
                        if headers
                            .get(axum::http::header::AUTHORIZATION)
                            .and_then(|v| v.to_str().ok())
                            != Some("Bearer tok")
                        {
                            return (axum::http::StatusCode::UNAUTHORIZED, axum::Json(payload));
                        }
                        (axum::http::StatusCode::OK, axum::Json(payload))
                    }
                }),
            )
            .route(
                "/api/v1/registry/skill/{slug}/{version}/bundle",
                axum::routing::get(
                    move |headers: axum::http::HeaderMap,
                          axum::extract::Path((slug, version)): axum::extract::Path<(
                        String,
                        String,
                    )>| async move {
                        if headers
                            .get(axum::http::header::AUTHORIZATION)
                            .and_then(|v| v.to_str().ok())
                            != Some("Bearer tok")
                        {
                            return (axum::http::StatusCode::UNAUTHORIZED, Vec::new());
                        }
                        if slug != "demo-skill" || version != "v2" {
                            return (axum::http::StatusCode::NOT_FOUND, Vec::new());
                        }
                        (axum::http::StatusCode::OK, bundle_route.guard().clone())
                    },
                ),
            );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", listener.local_addr().unwrap());
        let server = tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });

        let cloud = CloudClient {
            base_url: base,
            token: "tok".into(),
        };
        let summary = pull_skills_at(&cloud, &skills_home).await.unwrap();
        assert_eq!(summary["updated"], serde_json::json!(["demo-skill"]));
        assert_eq!(summary["removed"], serde_json::json!(["stale-skill"]));
        assert_eq!(summary["failed"], serde_json::json!([]));
        let skill_dir = skills_home.join(".agents/skills/demo-skill");
        let skill_md = std::fs::read_to_string(skill_dir.join("SKILL.md")).unwrap();
        assert!(skill_md.contains("PULLED-BODY"));
        assert!(
            skill_dir.join("agents/guild.yaml").exists(),
            "pulled dir carries the provenance sidecar"
        );
        assert!(
            user_dir.join("SKILL.md").exists(),
            "a plain user dir is never touched"
        );

        // The empty payload (every pin gone) converges the pulled dir away.
        *payload.guard() = serde_json::json!({"skills": []});
        let summary = pull_skills_at(&cloud, &skills_home).await.unwrap();
        assert_eq!(summary["removed"], serde_json::json!(["demo-skill"]));
        assert!(!skill_dir.exists());
        assert!(user_dir.join("SKILL.md").exists());

        server.abort();
        std::fs::remove_dir_all(temp).unwrap();
    }
    async fn hub_request(
        req_tx: &tokio::sync::mpsc::UnboundedSender<String>,
        resp_rx: &mut tokio::sync::mpsc::UnboundedReceiver<String>,
        request_id: &str,
        op: &str,
        payload: serde_json::Value,
    ) -> Result<serde_json::Value, String> {
        req_tx
            .send(
                serde_json::json!({
                    "type": "machine_request",
                    "request_id": request_id,
                    "op": op,
                    "payload": payload,
                })
                .to_string(),
            )
            .unwrap();
        let text = tokio::time::timeout(Duration::from_secs(5), resp_rx.recv())
            .await
            .expect("machine answered in time")
            .expect("machine socket closed");
        let value: serde_json::Value = serde_json::from_str(&text).unwrap();
        assert_eq!(value["type"], "machine_response");
        assert_eq!(value["request_id"], request_id);
        if value["ok"].as_bool().unwrap_or(false) {
            Ok(value["payload"].clone())
        } else {
            Err(value["error"].as_str().unwrap_or_default().to_string())
        }
    }
    #[tokio::test]
    async fn capability_discovery_is_versioned_and_unknown_operations_are_rejected() {
        let caps = machine_request_result("capabilities", &serde_json::json!({}))
            .await
            .unwrap();
        assert_eq!(
            caps["operations"],
            serde_json::json!([
                "skills.sync_v1",
                "fs_home",
                "fs_list",
                "fs.read_raw_v1",
                "fs.read_project_v1",
                "fs.write_project_v1",
                "machine_read",
                "machine_write",
                "machine_edit",
                "machine_exec",
                "project_read",
                "project_write",
                "project_edit",
                "project_exec",
                "fs.stat_v1",
                "fs.fetch_v1"
            ])
        );
        for retired in [
            "context.prepare_v1",
            "artifact.prefetch_v1",
            "skills.sync_v2",
        ] {
            assert!(
                machine_request_result(retired, &serde_json::json!({}))
                    .await
                    .is_err(),
                "{retired}"
            );
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn project_file_ops_check_the_root_and_size_on_the_machine() {
        let root = temp_scoped_dir("project-read");
        let outside = temp_scoped_dir("project-read-outside");
        std::fs::write(root.join("inside.txt"), b"fixture").unwrap();
        std::fs::write(root.join("large.txt"), vec![b'a'; 64 * 1024 + 1]).unwrap();
        std::fs::write(outside.join("private.txt"), b"outside").unwrap();
        std::os::unix::fs::symlink(outside.join("private.txt"), root.join("link.txt")).unwrap();

        let workdir = root.to_str().unwrap();
        for (path, allowed) in [
            ("inside.txt", true),
            ("large.txt", false),
            ("link.txt", false),
            ("../private.txt", false),
        ] {
            let args = serde_json::json!({ "path": path }).to_string();
            let result = execute_client_tool(PROJECT_READ_OP, &args, Some(workdir), None).await;
            assert_eq!(!result.is_error, allowed, "{path}: {}", result.content);
        }

        for (path, allowed) in [
            ("inside.txt", true),
            ("link.txt", false),
            ("../private.txt", false),
        ] {
            let args = serde_json::json!({ "path": path, "content": "updated" }).to_string();
            let result = execute_client_tool(PROJECT_WRITE_OP, &args, Some(workdir), None).await;
            assert_eq!(!result.is_error, allowed, "{path}: {}", result.content);
        }
        assert_eq!(std::fs::read(root.join("inside.txt")).unwrap(), b"updated");
        assert_eq!(
            std::fs::read(outside.join("private.txt")).unwrap(),
            b"outside"
        );

        std::fs::remove_dir_all(root).unwrap();
        std::fs::remove_dir_all(outside).unwrap();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn paired_project_tools_support_read_write_edit_and_exec() {
        use base64::Engine as _;

        let root = temp_scoped_dir("paired-project-tools");
        let outside = temp_scoped_dir("paired-project-outside");
        std::fs::create_dir_all(root.join("sub")).unwrap();
        std::fs::write(root.join("notes.txt"), "hello world\r\nhello again").unwrap();
        let bin_bytes: Vec<u8> = vec![0x89, 0x50, 0x4e, 0x47, 0x00, 0xff];
        std::fs::write(root.join("icon.bin"), &bin_bytes).unwrap();
        std::fs::write(outside.join("secret.txt"), "secret").unwrap();
        std::os::unix::fs::symlink(outside.join("secret.txt"), root.join("escape.txt")).unwrap();

        let workdir = root.to_str().unwrap();

        // project_read: exact UTF-8 text + byte size
        let read_txt = execute_client_tool(
            PROJECT_READ_TOOL,
            &serde_json::json!({ "path": "notes.txt" }).to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(!read_txt.is_error, "{}", read_txt.content);
        let parsed: serde_json::Value = serde_json::from_str(&read_txt.content).unwrap();
        assert_eq!(parsed["encoding"], "utf-8");
        assert_eq!(parsed["content"], "hello world\r\nhello again");
        assert_eq!(parsed["size"], "hello world\r\nhello again".len());

        // project_read: exact base64 binary + byte size
        let read_bin = execute_client_tool(
            PROJECT_READ_TOOL,
            &serde_json::json!({ "path": "icon.bin" }).to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(!read_bin.is_error, "{}", read_bin.content);
        let parsed: serde_json::Value = serde_json::from_str(&read_bin.content).unwrap();
        assert_eq!(parsed["encoding"], "base64");
        assert_eq!(parsed["size"], bin_bytes.len());
        assert_eq!(
            base64::engine::general_purpose::STANDARD
                .decode(parsed["content_base64"].as_str().unwrap())
                .unwrap(),
            bin_bytes
        );

        // project_read: rejects escape and symlink outside root
        for bad in ["../secret.txt", "escape.txt", "/etc/passwd"] {
            let res = execute_client_tool(
                PROJECT_READ_TOOL,
                &serde_json::json!({ "path": bad }).to_string(),
                Some(workdir),
                None,
            )
            .await;
            assert!(res.is_error, "{bad} must be rejected");
        }

        // project_write: exact text and exact base64 binary
        let write_txt = execute_client_tool(
            PROJECT_WRITE_TOOL,
            &serde_json::json!({ "path": "sub/out.txt", "content": "line1\r\nline2" }).to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(!write_txt.is_error, "{}", write_txt.content);
        assert_eq!(
            std::fs::read(root.join("sub/out.txt")).unwrap(),
            b"line1\r\nline2"
        );

        let write_bin = execute_client_tool(
            PROJECT_WRITE_TOOL,
            &serde_json::json!({
                "path": "sub/copy.bin",
                "content_base64": base64::engine::general_purpose::STANDARD.encode(&bin_bytes)
            })
            .to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(!write_bin.is_error, "{}", write_bin.content);
        assert_eq!(std::fs::read(root.join("sub/copy.bin")).unwrap(), bin_bytes);

        // project_edit: rejects ambiguous match, succeeds on unique match, supports replace_all
        let ambig = execute_client_tool(
            PROJECT_EDIT_TOOL,
            &serde_json::json!({
                "path": "notes.txt",
                "old_text": "hello",
                "new_text": "hi"
            })
            .to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(ambig.is_error);
        let ambig_val: serde_json::Value = serde_json::from_str(&ambig.content).unwrap();
        assert_eq!(ambig_val["code"], "ambiguous");

        let unique = execute_client_tool(
            PROJECT_EDIT_TOOL,
            &serde_json::json!({
                "path": "notes.txt",
                "old_text": "hello world",
                "new_text": "greetings world"
            })
            .to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(!unique.is_error, "{}", unique.content);
        assert_eq!(
            std::fs::read_to_string(root.join("notes.txt")).unwrap(),
            "greetings world\r\nhello again"
        );

        let missing = execute_client_tool(
            PROJECT_EDIT_TOOL,
            &serde_json::json!({
                "path": "notes.txt",
                "old_text": "does not exist",
                "new_text": "x"
            })
            .to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(missing.is_error);
        let missing_val: serde_json::Value = serde_json::from_str(&missing.content).unwrap();
        assert_eq!(missing_val["code"], "not_found");

        // project_exec: directory discovery + command execution in Project working directory
        let discover = execute_client_tool(
            PROJECT_EXEC_TOOL,
            &serde_json::json!({ "list_dir": "." }).to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(!discover.is_error, "{}", discover.content);
        let disc_val: serde_json::Value = serde_json::from_str(&discover.content).unwrap();
        let names: Vec<&str> = disc_val["entries"]
            .as_array()
            .unwrap()
            .iter()
            .map(|e| e["name"].as_str().unwrap())
            .collect();
        assert!(names.contains(&"sub"));
        assert!(names.contains(&"notes.txt"));

        let exec_cmd = execute_client_tool(
            PROJECT_EXEC_TOOL,
            &serde_json::json!({ "command": "pwd && ls sub" }).to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(!exec_cmd.is_error, "{}", exec_cmd.content);
        assert!(exec_cmd.content.contains("out.txt"));

        let exec_escape = execute_client_tool(
            PROJECT_EXEC_TOOL,
            &serde_json::json!({ "command": "pwd", "cwd": "../" }).to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(exec_escape.is_error);

        std::fs::remove_dir_all(root).unwrap();
        std::fs::remove_dir_all(outside).unwrap();
    }

    /// The raw file ops over the dispatch path: exact bytes (CRLF, no final
    /// newline, past read_file's 2000-line and 64 KB limits), stat, and
    /// `{"code","message"}` failures.
    #[tokio::test]
    async fn raw_file_ops_dispatch_exact_bytes_and_coded_errors() {
        use base64::Engine as _;
        let dir = temp_scoped_dir("raw-ops");
        let text = (0..3000)
            .map(|i| format!("row {i} padded to push past the model read cap"))
            .collect::<Vec<_>>()
            .join("\r\n");
        std::fs::write(dir.join("big.txt"), &text).unwrap();
        let workdir = dir.to_string_lossy().to_string();
        let args = serde_json::json!({"path": "big.txt"}).to_string();
        let read = execute_client_tool(RAW_READ_OP, &args, Some(&workdir), None).await;
        assert!(!read.is_error, "{}", read.content);
        let value: serde_json::Value = serde_json::from_str(&read.content).unwrap();
        let bytes = base64::engine::general_purpose::STANDARD
            .decode(value["data_b64"].as_str().unwrap())
            .unwrap();
        assert_eq!(bytes, text.as_bytes());

        let stat = execute_client_tool(RAW_STAT_OP, &args, Some(&workdir), None).await;
        let value: serde_json::Value = serde_json::from_str(&stat.content).unwrap();
        assert_eq!(value["kind"], "file");
        assert_eq!(value["size"], text.len());

        let missing = serde_json::json!({"path": "nope.txt"}).to_string();
        let read = execute_client_tool(RAW_READ_OP, &missing, Some(&workdir), None).await;
        assert!(read.is_error);
        let value: serde_json::Value = serde_json::from_str(&read.content).unwrap();
        assert_eq!(value["code"], "not_found");
        let stat = execute_client_tool(RAW_STAT_OP, &missing, Some(&workdir), None).await;
        assert!(!stat.is_error);
        assert_eq!(stat.content, r#"{"exists":false}"#);

        let none = execute_client_tool(RAW_READ_OP, &args, None, None).await;
        assert!(none.is_error);

        // A fetch needs the link's cloud session and a real artifact id:
        // bytes never ride the socket, so there is no payload to write.
        let fetch =
            serde_json::json!({"path": "out/report.pdf", "artifact_id": uuid::Uuid::now_v7()})
                .to_string();
        let unsessioned = execute_client_tool(RAW_FETCH_OP, &fetch, Some(&workdir), None).await;
        assert!(unsessioned.is_error);
        assert!(
            unsessioned.content.contains("cloud session"),
            "{}",
            unsessioned.content
        );
        let bad = serde_json::json!({"path": "out/report.pdf", "artifact_id": "nope"}).to_string();
        let unparsed = execute_client_tool(RAW_FETCH_OP, &bad, Some(&workdir), None).await;
        assert!(unparsed.is_error);
        assert!(
            unparsed.content.contains("not a uuid"),
            "{}",
            unparsed.content
        );
        assert!(!dir.join("out/report.pdf").exists());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[tokio::test]
    async fn config_change_cancels_a_stalled_upgrade() {
        ensure_crypto_provider();
        let entered = Arc::new(tokio::sync::Notify::new());
        let notify = entered.clone();
        let app = axum::Router::new()
            .route(
                "/api/v1/ws/ticket",
                axum::routing::post(|| async {
                    axum::Json(serde_json::json!({"ticket":"fixture"}))
                }),
            )
            .route(
                "/api/v1/ws",
                axum::routing::get(move || {
                    let notify = notify.clone();
                    async move {
                        notify.notify_one();
                        std::future::pending::<axum::http::StatusCode>().await
                    }
                }),
            );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base_url = format!("http://{}", listener.local_addr().unwrap());
        let server = tokio::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });
        let config = MachineLinkConfig { base_url, ..cfg() };
        let (tx, mut rx) = watch::channel(Some(config.clone()));
        let (_shutdown, mut stop) = watch::channel(false);
        let session = tokio::spawn(async move {
            ws_session(
                &config,
                &MachineMeta::default(),
                Uuid::now_v7(),
                &mut rx,
                &mut stop,
            )
            .await
        });
        tokio::time::timeout(Duration::from_secs(3), entered.notified())
            .await
            .unwrap();
        tx.send(None).unwrap();
        assert!(matches!(
            tokio::time::timeout(Duration::from_secs(1), session)
                .await
                .unwrap()
                .unwrap(),
            LinkEnd::Closed
        ));
        server.abort();
    }

    #[tokio::test]
    async fn backoff_retries_unchanged_config_and_signout_but_stops_on_shutdown() {
        let config = cfg();
        let (tx, mut rx) = watch::channel(Some(config.clone()));
        let (shutdown, mut stop) = watch::channel(false);
        assert!(!wait_for_config_change_or_backoff(&mut rx, &config, 0, &mut stop).await);
        tx.send(None).unwrap();
        assert!(!wait_for_config_change_or_backoff(&mut rx, &config, 0, &mut stop).await);
        shutdown.send(true).unwrap();
        assert!(wait_for_config_change_or_backoff(&mut rx, &config, 0, &mut stop).await);
    }

    #[test]
    fn fill_sync_urls_builds_urls_only_from_valid_segments() {
        let mut payload = serde_json::json!({"skills": [
            {"slug": "demo", "version": "1.2.0"},
            {"slug": "demo", "version": "../../admin"},
            {"slug": "../x", "version": "1"},
            {"slug": "kept", "version": "1", "url": "https://signed/url"},
        ]});
        fill_sync_urls(&mut payload, "http://hub");
        let urls: Vec<_> = payload["skills"]
            .as_array()
            .unwrap()
            .iter()
            .map(|e| e["url"].as_str().map(str::to_owned))
            .collect();
        assert_eq!(
            urls,
            vec![
                Some("http://hub/api/v1/registry/skill/demo/1.2.0/bundle".to_owned()),
                None,
                None,
                Some("https://signed/url".to_owned()),
            ]
        );
    }

    #[test]
    fn reconnect_delay_grows_exponentially_with_full_jitter_and_caps() {
        assert_eq!(reconnect_delay(0, 0.0), Duration::ZERO);
        assert_eq!(reconnect_delay(0, 1.0), Duration::from_secs(1));
        assert_eq!(reconnect_delay(1, 1.0), Duration::from_secs(2));
        assert_eq!(reconnect_delay(3, 0.5), Duration::from_secs(4));
        assert_eq!(reconnect_delay(6, 1.0), RECONNECT_CAP);
        assert_eq!(reconnect_delay(40, 1.0), RECONNECT_CAP);
        assert_eq!(reconnect_delay(u32::MAX, 0.25), RECONNECT_CAP / 4);
        for _ in 0..1000 {
            let unit = jitter_unit();
            assert!((0.0..1.0).contains(&unit), "{unit}");
        }
    }

    #[test]
    fn websocket_url_is_ws_with_encoded_query_and_meta() {
        let meta = MachineMeta {
            fingerprint: Some("abc-123".into()),
            os: Some("linux".into()),
            os_version: Some("6.1".into()),
            app_version: Some("0.5.12".into()),
        };
        let url = websocket_url(&cfg(), &meta, uuid::Uuid::now_v7(), "tk").unwrap();
        assert_eq!(url.scheme(), "ws");
        assert!(url.path().ends_with("/api/v1/ws"));
        let q = url.query().unwrap();
        assert!(q.contains("client_id=client-1"));
        assert!(q.contains("machine_id=machine-1"));
        assert!(q.contains("machine_name=box"));
        assert!(q.contains("machine_fingerprint=abc-123"));
        assert!(q.contains("machine_os=linux"));
        assert!(q.contains("machine_os_version=6.1"));
        assert!(q.contains("machine_app_version=0.5.12"));
        assert!(q.contains("instance_id="));
        assert!(q.contains("resume=false"));
        assert!(q.contains("ticket="));
        // Trailing slash on the base must not double up the path.
        let mut c = cfg();
        c.base_url = "http://localhost:18080/".into();
        let url2 = websocket_url(&c, &meta, uuid::Uuid::now_v7(), "tk").unwrap();
        assert_eq!(url2.path(), "/api/v1/ws");
    }

    #[test]
    fn websocket_url_upgrades_https_to_wss() {
        let mut c = cfg();
        c.base_url = "https://guild.example.com".into();
        let url = websocket_url(&c, &MachineMeta::default(), uuid::Uuid::now_v7(), "tk").unwrap();
        assert_eq!(url.scheme(), "wss");
        assert_eq!(url.host_str(), Some("guild.example.com"));
        assert!(url.query().unwrap().contains("ticket=tk"));
    }

    #[test]
    fn meta_collects_os_and_app_version() {
        let meta = machine_meta();
        assert_eq!(meta.os.as_deref(), Some(std::env::consts::OS));
        assert_eq!(meta.app_version.as_deref(), Some(env!("CARGO_PKG_VERSION")));
    }

    #[test]
    fn adopt_identity_generates_stable_ids() {
        let mut stored = session_store::StoredSession {
            base_url: "http://x".into(),
            token: "t".into(),
            email: None,
            machine_id: None,
            client_id: None,
            machine_name: None,
            org_name: None,
            org_logo_url: None,
        };
        let first = adopt_identity(&mut stored, "m-1");
        assert_eq!(first.machine_id, "m-1");
        let cid = first.client_id.clone();
        // Re-adopt keeps the generated client id and label.
        let second = adopt_identity(&mut stored, "m-1");
        assert_eq!(second.client_id, cid);
        assert!(!second.machine_name.is_empty());
    }

    #[test]
    fn execute_client_tool_requires_a_workdir() {
        let rt = tokio::runtime::Runtime::new().unwrap();
        let out = rt.block_on(execute_client_tool("read_file", "{}", None, None));
        assert!(out.is_error);
        assert!(out.content.contains("no workspace folder"));
    }

    #[test]
    fn execute_client_tool_unknown_tool_errors() {
        let rt = tokio::runtime::Runtime::new().unwrap();
        let out = rt.block_on(execute_client_tool(
            "no_such_tool",
            "{}",
            Some(std::env::temp_dir().to_str().unwrap()),
            None,
        ));
        assert!(out.is_error);
        assert!(out.content.contains("unknown tool"));
    }

    #[tokio::test]
    async fn executor_preserves_images() {
        let dir = temp_scoped_dir("tool-media");
        std::fs::write(dir.join("picture.png"), b"png-fixture").unwrap();
        let image =
            execute_client_tool("read_file", r#"{"path":"picture.png"}"#, dir.to_str(), None).await;
        assert!(!image.is_error, "{}", image.content);
        assert_eq!(image.images.len(), 1);
        assert!(image.images[0].starts_with("data:image/png;base64,"));
        std::fs::remove_dir_all(dir).unwrap();
    }

    fn temp_scoped_dir(label: &str) -> std::path::PathBuf {
        let dir =
            std::env::temp_dir().join(format!("guild-fs-list-{label}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn fs_list_lists_dirs_first_and_reports_no_truncation_below_the_cap() {
        let rt = tokio::runtime::Runtime::new().unwrap();
        let dir = temp_scoped_dir("small");
        std::fs::create_dir(dir.join("b-dir")).unwrap();
        std::fs::create_dir(dir.join("a-dir")).unwrap();
        std::fs::write(dir.join("b-file"), "x").unwrap();
        std::fs::write(dir.join("a-file"), "x").unwrap();
        let result = rt
            .block_on(machine_request_result(
                "fs_list",
                &serde_json::json!({ "path": dir.to_string_lossy() }),
            ))
            .unwrap();
        assert_eq!(result["truncated"], serde_json::Value::Null);
        let entries = result["entries"].as_array().unwrap();
        let names: Vec<&str> = entries
            .iter()
            .map(|e| e["name"].as_str().unwrap())
            .collect();
        assert_eq!(names, vec!["a-dir", "b-dir", "a-file", "b-file"]);
        assert!(entries.iter().all(|e| e["is_dir"].is_boolean()));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn fs_list_rejects_relative_and_missing_paths() {
        let rt = tokio::runtime::Runtime::new().unwrap();
        for payload in [
            serde_json::json!({ "path": "relative/dir" }),
            serde_json::json!({ "path": "." }),
            serde_json::json!({}),
        ] {
            assert!(
                rt.block_on(machine_request_result("fs_list", &payload))
                    .is_err(),
                "fs_list must reject {payload}"
            );
        }
        assert!(rt
            .block_on(machine_request_result(
                "fs_read",
                &serde_json::json!({ "path": "/etc/hostname" }),
            ))
            .is_err_and(|e| e.contains("unknown op")));
    }

    #[test]
    fn fs_list_caps_entries_and_marks_truncation() {
        let rt = tokio::runtime::Runtime::new().unwrap();
        let dir = temp_scoped_dir("big");
        for i in 0..(FS_LIST_MAX_ENTRIES + 5) {
            std::fs::write(dir.join(format!("f{i:05}")), "x").unwrap();
        }
        let result = rt
            .block_on(machine_request_result(
                "fs_list",
                &serde_json::json!({ "path": dir.to_string_lossy() }),
            ))
            .unwrap();
        assert_eq!(result["truncated"], serde_json::json!(true));
        assert_eq!(
            result["entries"].as_array().unwrap().len(),
            FS_LIST_MAX_ENTRIES
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// The tag-peek classifier parses only the executor-relevant variants;
    /// display frames, unknown variants, and non-JSON text are all Other —
    /// server protocol evolution cannot end the executor session.
    #[test]
    fn classifier_ignores_display_unknown_and_malformed_frames() {
        let live = serde_json::json!({
            "type": "live_frame",
            "chat_id": uuid::Uuid::nil(),
            "generation_id": uuid::Uuid::nil(),
            "seq": 1,
            "event": {"type": "brand_new_stream_variant"}
        });
        for text in [
            live.to_string(),
            r#"{"type":"thread_list","chats":[]}"#.to_string(),
            "not json at all".to_string(),
            r#"{"no_type_tag": true}"#.to_string(),
            // A tool_dispatch that fails its typed parse is not fatal either.
            r#"{"type":"tool_dispatch","chat_id":42}"#.to_string(),
        ] {
            assert!(
                matches!(classify_server_frame(&text), ServerFrame::Other),
                "frame must be ignored, not fatal: {text}"
            );
        }
        assert!(matches!(
            classify_server_frame(r#"{"type":"displaced"}"#),
            ServerFrame::Displaced
        ));
        assert!(matches!(
            classify_server_frame(r#"{"type":"auth_required"}"#),
            ServerFrame::AuthRequired
        ));
        let dispatch = serde_json::json!({
            "type": "tool_dispatch",
            "chat_id": uuid::Uuid::nil(),
            "call_id": "c1",
            "name": "execute",
            "arguments": "{}"
        });
        match classify_server_frame(&dispatch.to_string()) {
            ServerFrame::ToolDispatch { call_id, name, .. } => {
                assert_eq!((call_id.as_str(), name.as_str()), ("c1", "execute"));
            }
            _ => panic!("tool_dispatch must classify"),
        }
    }

    /// The persisted session implies a link config only when it carries the
    /// machine identity; a missing store is a signed-out session.
    #[test]
    fn config_from_store_needs_the_machine_identity() {
        let dir = std::env::temp_dir().join(format!("guild-link-store-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("token.json");
        assert_eq!(config_from_store(&path), None, "no store = signed out");
        session_store::save(
            &path,
            &session_store::StoredSession {
                base_url: "http://x".into(),
                token: "t".into(),
                email: None,
                machine_id: None,
                client_id: None,
                machine_name: None,
                org_name: None,
                org_logo_url: None,
            },
        )
        .unwrap();
        assert_eq!(config_from_store(&path), None, "no identity = parked link");
        let mut stored = session_store::load(&path).unwrap();
        stored.machine_id = Some("m-1".into());
        stored.client_id = Some("c-1".into());
        session_store::save(&path, &stored).unwrap();
        let cfg = config_from_store(&path).expect("identity present");
        assert_eq!(cfg.machine_id, "m-1");
        assert_eq!(cfg.client_id, "c-1");
        assert_eq!(cfg.token, "t");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Auth transitions performed by another process land only in
    /// token.json: the watcher must republish a fresh pair, a re-login, and
    /// a sign-out (removal → None) onto the link's channel, and dedup
    /// against the config it already holds.
    #[tokio::test]
    async fn token_store_watcher_publishes_pair_relogin_and_signout() {
        let dir = std::env::temp_dir().join(format!("guild-link-watch-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("token.json");
        let links = LinkRegistry::new();
        let mut rx = links.subscribe_or_create("http://x");
        let (shutdown_tx, shutdown_rx) = watch::channel(false);
        let session = Arc::new(std::sync::Mutex::new(
            crate::jsonrpc_loop::EngineState::default(),
        ));
        let watched = session.clone();
        tokio::spawn(watch_token_store(
            path.clone(),
            watched,
            links.clone(),
            shutdown_rx,
            Duration::from_millis(20),
        ));
        let next = async |rx: &mut watch::Receiver<Option<MachineLinkConfig>>| {
            tokio::time::timeout(Duration::from_secs(5), async {
                rx.changed().await.ok()?;
                rx.borrow().clone()
            })
            .await
            .expect("watcher published in time")
        };
        let store = |token: &str| session_store::StoredSession {
            base_url: "http://x".into(),
            token: token.into(),
            email: None,
            machine_id: Some("m-1".into()),
            client_id: Some("c-1".into()),
            machine_name: Some("box".into()),
            org_name: None,
            org_logo_url: None,
        };
        // Fresh pair (file appears): the link comes up with the new token.
        session_store::save(&path, &store("t1")).unwrap();
        assert_eq!(next(&mut rx).await.unwrap().token, "t1");
        // Re-login (token rotates): the link follows, and the in-memory
        // session adopts the new token.
        session_store::save(&path, &store("t2")).unwrap();
        assert_eq!(next(&mut rx).await.unwrap().token, "t2");
        assert_eq!(
            session.guard().auth.cloud().unwrap().token,
            "t2",
            "EngineState.auth follows the reloaded store"
        );
        // A store change that resolves to the config already held dedups:
        // no publish, the channel stays quiet (mtime re-save of the same
        // session).
        session_store::save(&path, &store("t2")).unwrap();
        let quiet = tokio::time::timeout(Duration::from_millis(300), rx.changed()).await;
        assert!(quiet.is_err(), "no publish for an unchanged config");
        // Sign-out (file removed): the link comes down.
        session_store::clear(&path).unwrap();
        assert_eq!(next(&mut rx).await, None);
        // The in-memory session followed every store change and the
        // sign-out cleared it.
        assert!(session.guard().auth.cloud().is_none());
        shutdown_tx.send(true).ok();
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Another process switches token.json from account A to B while the
    /// daemon holds the link: the daemon session adopts B.
    #[tokio::test]
    async fn token_store_watcher_account_switch_adopts_the_new_principal() {
        let dir = std::env::temp_dir().join(format!("guild-link-switch-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("token.json");
        let store = |token: &str, email: &str| session_store::StoredSession {
            base_url: "http://x".into(),
            token: token.into(),
            email: Some(email.into()),
            machine_id: Some("m-1".into()),
            client_id: Some("c-1".into()),
            machine_name: Some("box".into()),
            org_name: None,
            org_logo_url: None,
        };
        session_store::save(&path, &store("ta", "a@b")).unwrap();
        let mut initial = crate::jsonrpc_loop::EngineState::default();
        initial.auth.adopt_stored(&store("ta", "a@b"));
        let session = Arc::new(std::sync::Mutex::new(initial));
        let links = LinkRegistry::new();
        let mut rx = links.subscribe_or_create("http://x");
        let (shutdown_tx, shutdown_rx) = watch::channel(false);
        tokio::spawn(watch_token_store(
            path.clone(),
            session.clone(),
            links.clone(),
            shutdown_rx,
            Duration::from_millis(20),
        ));
        // First poll adopts the same principal.
        tokio::time::timeout(Duration::from_secs(5), rx.changed())
            .await
            .unwrap()
            .unwrap();
        assert_eq!(session.guard().auth.email(), Some("a@b"));
        session_store::save(&path, &store("tb", "b@b")).unwrap();
        tokio::time::timeout(Duration::from_secs(5), rx.changed())
            .await
            .unwrap()
            .unwrap();
        {
            let s = session.guard();
            assert_eq!(s.auth.email(), Some("b@b"));
            assert_eq!(s.auth.cloud().map(|c| c.token.as_str()), Some("tb"));
        }
        shutdown_tx.send(true).ok();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn project_read_max_size_files_omit_duplicate_data_b64() {
        use base64::Engine as _;

        const TWO_MIB: usize = 2 * 1024 * 1024;
        let root = temp_scoped_dir("project-read-max-size");
        let workdir = root.to_str().unwrap();

        // 2 MiB UTF-8 text file
        let line = b"0123456789abcdef0123456789abcde\n"; // 32 bytes
        let mut text_bytes = Vec::with_capacity(TWO_MIB);
        while text_bytes.len() < TWO_MIB {
            text_bytes.extend_from_slice(line);
        }
        text_bytes.truncate(TWO_MIB);
        std::fs::write(root.join("large.txt"), &text_bytes).unwrap();

        // 2 MiB binary file with NUL and non-UTF-8 bytes
        let mut bin_bytes = vec![0u8; TWO_MIB];
        for (i, b) in bin_bytes.iter_mut().enumerate() {
            *b = (i % 256) as u8;
        }
        std::fs::write(root.join("large.bin"), &bin_bytes).unwrap();

        let read_txt = execute_client_tool(
            PROJECT_READ_TOOL,
            &serde_json::json!({ "path": "large.txt" }).to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(!read_txt.is_error, "text read failed: {}", read_txt.content);
        assert!(
            read_txt.content.len() < 3 * 1024 * 1024,
            "text payload should stay compact without duplicate data_b64, got {} bytes",
            read_txt.content.len()
        );
        let parsed_txt: serde_json::Value = serde_json::from_str(&read_txt.content).unwrap();
        assert_eq!(parsed_txt["encoding"], "utf-8");
        assert_eq!(parsed_txt["size"], TWO_MIB);
        assert!(
            parsed_txt.get("data_b64").is_none(),
            "text project_read must not include duplicate data_b64"
        );
        assert!(
            parsed_txt.get("content_base64").is_none(),
            "text project_read must not include content_base64"
        );
        assert_eq!(
            parsed_txt["content"].as_str().unwrap().as_bytes(),
            text_bytes.as_slice()
        );

        let read_bin = execute_client_tool(
            PROJECT_READ_TOOL,
            &serde_json::json!({ "path": "large.bin" }).to_string(),
            Some(workdir),
            None,
        )
        .await;
        assert!(
            !read_bin.is_error,
            "binary read failed: {}",
            read_bin.content
        );
        assert!(
            read_bin.content.len() < 3 * 1024 * 1024,
            "binary payload should stay compact without duplicate data_b64, got {} bytes",
            read_bin.content.len()
        );
        let parsed_bin: serde_json::Value = serde_json::from_str(&read_bin.content).unwrap();
        assert_eq!(parsed_bin["encoding"], "base64");
        assert_eq!(parsed_bin["size"], TWO_MIB);
        assert!(
            parsed_bin.get("data_b64").is_none(),
            "binary project_read must not include duplicate data_b64"
        );
        assert!(
            parsed_bin.get("content").is_none(),
            "binary project_read must not include content"
        );
        let decoded = base64::engine::general_purpose::STANDARD
            .decode(parsed_bin["content_base64"].as_str().unwrap())
            .unwrap();
        assert_eq!(decoded, bin_bytes);

        std::fs::remove_dir_all(root).unwrap();
    }
}

#[cfg(test)]
mod error_frame_tests {
    use super::*;
    use uuid::Uuid;

    /// A server Error frame (rejected ToolResult, feed resync, thread_list
    /// failure) is non-terminal: the link must stay up — the session loop
    /// still answers Pings afterwards and ends Closed on the server's
    /// close, not Failed.
    #[tokio::test]
    async fn server_error_frame_does_not_end_the_link() {
        ensure_crypto_provider();
        use futures::{SinkExt, StreamExt};
        let entered = Arc::new(tokio::sync::Notify::new());
        let notify = entered.clone();
        let app = axum::Router::new()
            .route(
                "/api/v1/ws/ticket",
                axum::routing::post(|| async {
                    axum::Json(serde_json::json!({"ticket":"fixture"}))
                }),
            )
            .route(
                "/api/v1/ws",
                axum::routing::get(move |ws: axum::extract::ws::WebSocketUpgrade| {
                    let notify = notify.clone();
                    async move {
                        notify.notify_one();
                        ws.on_upgrade(move |socket| async move {
                            let (mut tx, mut rx) = socket.split();
                            // Consume the client's registration noise.
                            for _ in 0..20 {
                                match tokio::time::timeout(
                                    Duration::from_secs(2),
                                    rx.next(),
                                )
                                .await
                                {
                                    Ok(Some(Ok(axum::extract::ws::Message::Text(_)))) => break,
                                    Ok(Some(Ok(_))) => continue,
                                    _ => return,
                                }
                            }
                            let _ = tx
                                .send(axum::extract::ws::Message::text(
                                    serde_json::json!({"type":"error","message":"transient: rejected ToolResult"})
                                        .to_string(),
                                ))
                                .await;
                            // The loop must still answer pings after the error.
                            let _ = tx
                                .send(axum::extract::ws::Message::Ping(vec![1u8].into()))
                                .await;
                            for _ in 0..50 {
                                match tokio::time::timeout(
                                    Duration::from_millis(200),
                                    rx.next(),
                                )
                                .await
                                {
                                    Ok(Some(Ok(axum::extract::ws::Message::Pong(_)))) => {
                                        let _ = tx.close().await;
                                        return;
                                    }
                                    _ => continue,
                                }
                            }
                            let _ = tx.close().await;
                        })
                    }
                }),
            );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base_url = format!("http://{}", listener.local_addr().unwrap());
        let server = tokio::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });
        let config = MachineLinkConfig {
            base_url,
            token: "tok".into(),
            machine_id: Uuid::now_v7().to_string(),
            client_id: "client-1".into(),
            machine_name: "box".into(),
        };
        let (_tx, mut rx) = watch::channel(Some(config.clone()));
        let (_shutdown, mut stop) = watch::channel(false);
        let session = tokio::spawn(async move {
            ws_session(
                &config,
                &MachineMeta::default(),
                Uuid::now_v7(),
                &mut rx,
                &mut stop,
            )
            .await
        });
        entered.notified().await;
        let end = tokio::time::timeout(Duration::from_secs(15), session)
            .await
            .unwrap()
            .unwrap();
        assert!(
            matches!(end, LinkEnd::Closed),
            "an Error frame must not fail the link, got {end:?}"
        );
        server.abort();
    }
}
