//! Per-workspace enrollment for the independently managed Go connector.
//! The app supplies credentials through the bundled executable's stdin.
//! Closing the CLI socket or exiting the app leaves the service running.

use crate::machine_meta::{hostname_label, machine_meta};
use crate::session_store;
use crate::sync::LockExt;
use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;
use tokio::sync::watch;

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
/// Installs the process-level rustls crypto provider (ring). The tree
/// enables both ring and aws-lc-rs, so rustls refuses to auto-select —
/// every WS connect (even plain ws://) panics without this. Idempotent.
pub fn ensure_crypto_provider() {
    let _ = rustls::crypto::ring::default_provider().install_default();
}

#[derive(Clone, Default)]
pub struct LinkRegistry {
    channels: Arc<std::sync::Mutex<HashMap<String, ChannelEntry>>>,
    runner: Option<PathBuf>,
    changed: Arc<tokio::sync::Notify>,
    // Serialize IPC across auth changes, outside the engine's session mutex.
    applied: Arc<tokio::sync::Mutex<HashMap<String, MachineLinkConfig>>>,
}

/// One workspace's config channel. The keepalive receiver stays alive for
/// the channel's whole life: a watch channel with zero receivers closes —
/// sends fail and later subscribers would see stale values forever.
struct ChannelEntry {
    tx: watch::Sender<Option<MachineLinkConfig>>,
    _keepalive: watch::Receiver<Option<MachineLinkConfig>>,
}

impl LinkRegistry {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn bundled() -> anyhow::Result<Self> {
        // Resolve the packaged sibling only. Never search PATH for a
        // program that receives the member's session credential.
        let runner = std::env::current_exe()?
            .with_file_name(format!("guild-runner{}", std::env::consts::EXE_SUFFIX));
        Ok(Self {
            runner: Some(runner),
            ..Self::default()
        })
    }

    async fn invoke(runner: &Path, action: &str, payload: serde_json::Value) -> anyhow::Result<()> {
        use std::process::Stdio;
        use tokio::io::AsyncWriteExt;
        let mut cmd = tokio::process::Command::new(runner);
        #[cfg(windows)]
        cmd.creation_flags(0x08000000); // CREATE_NO_WINDOW
        let mut child = cmd
            .arg(action)
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .kill_on_drop(true)
            .spawn()?;
        let mut input = child.stdin.take().expect("piped stdin");
        let sent = input.write_all(&serde_json::to_vec(&payload)?).await;
        drop(input);
        let status = child.wait().await?;
        sent?;
        anyhow::ensure!(status.success(), "guild-runner {action} failed ({status})");
        Ok(())
    }

    /// One worker per desktop. Each retry snapshots current registrations under
    /// the same lock as explicit auth changes. No credentials live in the timer.
    pub async fn reconcile(&self, mut lifetime: watch::Receiver<()>) {
        let mut delay = Duration::from_secs(1);
        let mut retry = false;
        loop {
            tokio::select! {
                _ = lifetime.changed() => return,
                _ = self.changed.notified() => delay = Duration::from_secs(1),
                _ = tokio::time::sleep(delay), if retry => {
                    delay = (delay * 2).min(Duration::from_secs(60));
                }
            }
            retry = match self.sync(None).await {
                Ok(()) => false,
                Err(e) => {
                    eprintln!("guild: connector enrollment failed: {e}");
                    true
                }
            };
        }
    }

    /// Reconcile the latest published state. Explicit sign-out detaches
    /// even when another desktop process performed the original attach.
    pub async fn sync(&self, removed: Option<(String, String)>) -> anyhow::Result<()> {
        let Some(runner) = &self.runner else {
            return Ok(());
        };
        let mut applied = self.applied.lock().await;
        let desired: HashMap<_, _> = self
            .channels
            .guard()
            .iter()
            .filter_map(|(key, entry)| entry.tx.borrow().clone().map(|cfg| (key.clone(), cfg)))
            .collect();
        let mut detach: Vec<_> = applied
            .iter()
            .filter(|&(base, cfg)| {
                desired.get(base).map(|next| &next.machine_id) != Some(&cfg.machine_id)
            })
            .map(|(base, cfg)| (base.clone(), cfg.machine_id.clone()))
            .collect();
        if let Some(pair) = removed {
            if !detach.contains(&pair) && !desired.contains_key(&pair.0) {
                detach.push(pair);
            }
        }
        let mut failure = None;
        for (base, id) in detach {
            match Self::invoke(
                runner,
                "detach",
                serde_json::json!({"server":base,"machine_id":id}),
            )
            .await
            {
                Ok(()) => {
                    applied.remove(&base);
                }
                Err(e) => failure = Some(e),
            }
        }
        for (base, cfg) in desired {
            if applied.get(&base) == Some(&cfg) {
                continue;
            }
            if applied
                .get(&base)
                .is_some_and(|old| old.machine_id != cfg.machine_id)
            {
                continue;
            }
            let meta = machine_meta();
            let payload = serde_json::json!({
                "server":base, "token":cfg.token, "machine_id":cfg.machine_id, "label":cfg.machine_name,
                "hardware_fingerprint":meta.fingerprint, "os":meta.os,
                "os_version":meta.os_version, "app_version":meta.app_version
            });
            match Self::invoke(runner, "attach", payload).await {
                Ok(()) => {
                    applied.insert(base, cfg);
                }
                Err(e) => failure = Some(e),
            }
        }
        failure.map_or(Ok(()), Err)
    }

    /// Publish the configuration consumed by the next reconciliation.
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
        self.changed.notify_one();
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

    /// Remove the workspace from the desired configuration.
    pub fn drop_link(&self, base_url: &str) {
        let key = session_store::normalize_base(base_url);
        let sender = self.channels.guard().remove(&key);
        if let Some(entry) = sender {
            let _ = entry.tx.send(None);
            self.changed.notify_one();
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

    pub fn subscribe(&self, base_url: &str) -> Option<watch::Receiver<Option<MachineLinkConfig>>> {
        let key = session_store::normalize_base(base_url);
        self.channels.guard().get(&key).map(|e| e.tx.subscribe())
    }
}

/// Read the active workspace configuration from the session mirror.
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
            // A concurrent auth transition may have replaced the mirror
            // while this reader waited for the session mutex.
            if Some(store_sig(&path)) != sig {
                continue;
            }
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

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use std::os::unix::fs::PermissionsExt;

    #[tokio::test]
    async fn retries_without_another_auth_event_and_detaches_on_logout() {
        let root = std::env::temp_dir().join(format!("guild-link-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir(&root).unwrap();
        let runner = root.join("runner");
        std::fs::write(&runner, "#!/bin/sh\ncat >/dev/null\necho \"$1\" >> \"$0.calls\"\n[ $(wc -l < \"$0.calls\") -gt 1 ]\n").unwrap();
        std::fs::set_permissions(&runner, std::fs::Permissions::from_mode(0o700)).unwrap();
        let links = LinkRegistry {
            runner: Some(runner),
            ..Default::default()
        };
        let base = "https://guild.example.test";
        links.publish(
            base,
            Some(MachineLinkConfig {
                base_url: base.into(),
                token: "fixture".into(),
                machine_id: "machine".into(),
                machine_name: "WORKSTATION-A".into(),
                client_id: "client".into(),
            }),
        );
        let desktop = crate::jsonrpc_loop::Shared::new(crate::jsonrpc_loop::EngineState::default());
        let rx = desktop.connector_lifetime();
        let worker = links.clone();
        let task = tokio::spawn(async move { worker.reconcile(rx).await });
        tokio::time::timeout(Duration::from_secs(10), async {
            while !root.join("runner.calls").exists() {
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
            desktop.shutdown.send_replace(true);
            desktop.shutdown.send_replace(false);
            while links.applied.lock().await.is_empty() {
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
            links.drop_link(base);
            while !links.applied.lock().await.is_empty() {
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
        })
        .await
        .unwrap();
        drop(desktop);
        tokio::time::timeout(Duration::from_secs(2), task)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(
            std::fs::read_to_string(root.join("runner.calls")).unwrap(),
            "attach\nattach\ndetach\n"
        );
        std::fs::remove_dir_all(root).unwrap();
    }

    #[tokio::test]
    async fn enrollment_uses_private_stdin_and_detaches_only_the_removed_workspace() {
        let root = std::env::temp_dir().join(format!("guild-link-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir(&root).unwrap();
        let runner = root.join("guild-runner");
        let links = LinkRegistry {
            runner: Some(runner.clone()),
            ..Default::default()
        };
        let a = "https://one.example.test";
        let b = "https://two.example.test";
        let config = |base: &str| MachineLinkConfig {
            base_url: base.to_owned(),
            token: "fixture".into(),
            machine_id: "workstation".into(),
            machine_name: "WORKSTATION-A".into(),
            client_id: "client".into(),
        };
        links.publish(a, Some(config(a)));
        // Failed installation remains retryable.
        assert!(links.sync(None).await.is_err());
        std::fs::write(
            &runner,
            r#"#!/bin/sh
set -eu
test "$#" = 1
printf '%s ' "$1" >> "$0.log"
cat >> "$0.log"
printf '\n' >> "$0.log"
"#,
        )
        .unwrap();
        std::fs::set_permissions(&runner, std::fs::Permissions::from_mode(0o700)).unwrap();
        let (first, second) = tokio::join!(links.sync(None), links.sync(None));
        first.unwrap();
        second.unwrap();
        links.publish(b, Some(config(b)));
        links.sync(None).await.unwrap();
        links.drop_link(a);
        links
            .sync(Some((a.to_owned(), "workstation".into())))
            .await
            .unwrap();
        let log = std::fs::read_to_string(root.join("guild-runner.log")).unwrap();
        let requests: Vec<_> = log
            .lines()
            .map(|line| {
                let (action, data) = line.split_once(' ').unwrap();
                (
                    action,
                    serde_json::from_str::<serde_json::Value>(data).unwrap(),
                )
            })
            .collect();
        assert_eq!(requests.len(), 3);
        assert_eq!(requests[0].0, "attach");
        assert_eq!(requests[0].1["token"], "fixture");
        assert_eq!(requests[0].1["server"], a);
        assert_eq!(requests[1].1["server"], b);
        assert_eq!(
            requests[2],
            (
                "detach",
                serde_json::json!({"server":a,"machine_id":"workstation"})
            )
        );
        std::fs::remove_dir_all(root).unwrap();
    }
}
