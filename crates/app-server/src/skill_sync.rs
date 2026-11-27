//! Machine-side convergence of a workspace's installed Skills in the shared home scope.
//! Each workspace releases only its own bundle claims.

use crate::cloud::CloudClient;
use crate::registry_client::{self, SkillProvenance};
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;
use std::future::Future;
use std::path::Path;

/// Bundle download for the sync. The URL rides the sync payload
/// (short-TTL signed form) or falls back to the machine's own registry
/// endpoint, built by the link's dispatch arm. The machine's bearer goes
/// only to the server it is linked to: a URL on any other origin is a
/// signed URL and is fetched without credentials.
pub async fn fetch_bundle(cloud: &CloudClient, url: &str) -> Result<Vec<u8>, String> {
    let mut request = cloud.http_pub().get(url);
    if same_origin(url, &cloud.base_url) {
        request = request.bearer_auth(&cloud.token);
    }
    let resp = request
        .send()
        .await
        .map_err(|e| format!("bundle download failed: {e}"))?;
    let resp = CloudClient::check(resp)
        .await
        .map_err(|e| format!("bundle download failed: {e}"))?;
    let bytes = resp
        .bytes()
        .await
        .map_err(|e| format!("bundle download failed: {e}"))?;
    Ok(bytes.to_vec())
}

/// Whether two absolute URLs share scheme, host and port.
fn same_origin(url: &str, base: &str) -> bool {
    match (reqwest::Url::parse(url), reqwest::Url::parse(base)) {
        (Ok(a), Ok(b)) => a.origin() == b.origin(),
        _ => false,
    }
}

/// Converges `<root>/.agents/skills` to the payload's install list and
/// returns the `{updated, removed, failed}` summary.
pub async fn sync<F, Fut>(
    payload: &serde_json::Value,
    workspace: &str,
    fetch: F,
    root: &Path,
) -> Result<serde_json::Value, String>
where
    F: Fn(String) -> Fut,
    Fut: Future<Output = Result<Vec<u8>, String>>,
{
    let skills = payload["skills"].as_array().ok_or("missing skills array")?;
    let workspace = crate::session_store::normalize_base(workspace);
    let skills_dir = root.join(".agents").join("skills");
    let mut updated: Vec<String> = Vec::new();
    let mut removed: Vec<String> = Vec::new();
    let mut failed: Vec<serde_json::Value> = Vec::new();
    let mut desired: BTreeSet<String> = BTreeSet::new();
    // Per-entry isolation: one bad entry (bad slug, missing url/sha,
    // download, hash, extract, or swap failure) becomes an entry in
    // `failed` — the remaining entries still install and the removal phase
    // always runs, so converge never wedges on a single skill.
    for entry in skills {
        let slug = entry["slug"].as_str().unwrap_or("?");
        let outcome = install_entry(entry, slug, &fetch, &skills_dir, &workspace).await;
        // A failed entry is still a desired slug: its last-known-good
        // install stays on disk and must not be swept by the removal phase.
        desired.insert(slug.to_string());
        match outcome {
            Ok(()) => updated.push(slug.to_string()),
            Err(error) => failed.push(serde_json::json!({ "slug": slug, "error": error })),
        }
    }
    let removals = tokio::task::spawn_blocking(move || -> std::io::Result<Vec<_>> {
        let mut outcomes = Vec::new();
        let reader = match std::fs::read_dir(&skills_dir) {
            Ok(reader) => reader,
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(outcomes),
            Err(err) => return Err(err),
        };
        let _lock = registry_client::lock_skills(&skills_dir).map_err(std::io::Error::other)?;
        for entry in reader {
            let entry = entry?;
            let name = entry.file_name().to_string_lossy().into_owned();
            if desired.contains(&name) || !registry_client::valid_slug(&name) {
                continue;
            }
            let dir = entry.path();
            let Ok(mut p) = registry_client::installed_provenance(&dir, &name) else {
                continue;
            };
            if p.sync_workspaces.remove(&workspace).is_none() {
                continue;
            }
            if p.sync_workspaces.is_empty() {
                outcomes.push(
                    std::fs::remove_dir_all(&dir)
                        .map(|_| name.clone())
                        .map_err(|e| (name, e.to_string())),
                );
            } else if let Err(e) = registry_client::write_sidecar(&dir, &p) {
                outcomes.push(Err((name, e.to_string())));
            }
        }
        Ok(outcomes)
    })
    .await
    .map_err(|e| format!("skill removal task failed: {e}"))?
    .map_err(|e| format!("skill removal failed: {e}"))?;
    for outcome in removals {
        match outcome {
            Ok(name) => removed.push(name),
            Err((name, error)) => failed.push(serde_json::json!({ "slug": name, "error": error })),
        }
    }
    Ok(serde_json::json!({ "updated": updated, "removed": removed, "failed": failed }))
}

/// Installs one payload entry: download, sha-verify, then
/// [`registry_client::install_bundle`]. A failure anywhere leaves the
/// previous install untouched.
async fn install_entry<F, Fut>(
    entry: &serde_json::Value,
    slug: &str,
    fetch: &F,
    skills_dir: &Path,
    workspace: &str,
) -> Result<(), String>
where
    F: Fn(String) -> Fut,
    Fut: Future<Output = Result<Vec<u8>, String>>,
{
    if !registry_client::valid_slug(slug) {
        return Err(format!("invalid skill slug {slug:?}"));
    }
    let version = entry["version"].as_str().unwrap_or_default().to_string();
    let url = entry["url"]
        .as_str()
        .map(str::trim)
        .filter(|u| !u.is_empty())
        .ok_or_else(|| format!("skill {slug} has no bundle url"))?
        .to_string();
    let expected = entry["bundle_sha256"]
        .as_str()
        .map(str::trim)
        .map(str::to_lowercase)
        .unwrap_or_default();
    if expected.is_empty() {
        return Err(format!("skill {slug} has no bundle_sha256"));
    }
    let bytes = fetch(url)
        .await
        .map_err(|e| format!("{slug}: bundle download failed: {e}"))?;
    let actual = hex::encode(Sha256::digest(&bytes));
    if actual != expected {
        return Err(format!(
            "{slug}: bundle sha256 mismatch (expected {expected}, got {actual})"
        ));
    }
    let provenance = SkillProvenance {
        source: "registry".into(),
        slug: slug.to_string(),
        version,
        publisher: entry["publisher"].as_str().unwrap_or_default().to_string(),
        published_at: entry["published_at"]
            .as_str()
            .unwrap_or_default()
            .to_string(),
        installed_at: chrono::Utc::now().to_rfc3339(),
        bundle_hash: format!("sha256:{actual}"),
        sync_workspaces: [(workspace.to_owned(), format!("sha256:{actual}"))].into(),
        ..Default::default()
    };
    registry_client::install_bundle(bytes, skills_dir.join(slug), move |_| provenance)
        .await
        .map(|_| ())
}

#[cfg(test)]
mod tests {
    #[test]
    fn the_bearer_goes_only_to_the_linked_origin() {
        use super::same_origin;
        assert!(same_origin("http://hub:8080/api/v1/x", "http://hub:8080"));
        assert!(same_origin("https://hub/a", "https://hub/"));
        assert!(!same_origin(
            "https://bucket.s3.example/a?sig=1",
            "https://hub"
        ));
        assert!(!same_origin("http://hub/a", "https://hub"));
        assert!(!same_origin("http://hub:9000/a", "http://hub:8080"));
        assert!(!same_origin("/relative", "http://hub"));
    }

    use super::*;
    use guild_core::registry::pack_skill;
    use std::sync::{Arc, Mutex};

    fn temp_root(label: &str) -> std::path::PathBuf {
        let dir = std::env::temp_dir().join(format!(
            "guild-skill-sync-{label}-{}-{}",
            std::process::id(),
            uuid::Uuid::now_v7().simple()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn sha(bytes: &[u8]) -> String {
        hex::encode(Sha256::digest(bytes))
    }

    /// Builds a real bundle: a dir with one SKILL.md, packed with
    /// pack_skill (the same path a registry publish takes).
    fn test_bundle(slug: &str, body: &str) -> Vec<u8> {
        let src = temp_root("src");
        std::fs::create_dir_all(src.join(slug)).unwrap();
        std::fs::write(
            src.join(slug).join("SKILL.md"),
            format!("---\nname: {slug}\ndescription: t\n---\n{body}"),
        )
        .unwrap();
        let (bytes, _) = pack_skill(&src.join(slug), "v2").unwrap();
        let _ = std::fs::remove_dir_all(&src);
        bytes
    }

    fn sidecar_of(dir: &Path) -> Option<String> {
        std::fs::read_to_string(dir.join("agents/guild.yaml")).ok()
    }

    /// Installs the desired entry (sha-verified bundle extract + sidecar
    /// write), removes absent sidecar-carrying dirs, and leaves plain
    /// user dirs alone. An empty skills list converges to nothing.
    #[tokio::test]
    async fn sync_installs_updates_and_removes() {
        let root = temp_root("converge");
        let bytes = test_bundle("demo-skill", "two");
        let fetched = Arc::new(Mutex::new(Vec::new()));
        let payload = serde_json::json!({"skills": [
            {"slug": "demo-skill", "version": "v2", "bundle_sha256": sha(&bytes),
             "publisher": "Dana Levi", "published_at": "2026-05-12T09:00:00Z",
             "url": "http://hub/api/v1/registry/skill/demo-skill/v2/bundle"}
        ]});
        // A previous Guild install (sidecar) must be replaced by v2...
        let old = root.join(".agents/skills/demo-skill");
        std::fs::create_dir_all(old.join("agents")).unwrap();
        std::fs::write(old.join("SKILL.md"), "one").unwrap();
        registry_client::write_sidecar(
            &old,
            &SkillProvenance {
                source: "registry".into(),
                slug: "demo-skill".into(),
                sync_workspaces: [("https://guild.example.test".into(), "old".into())].into(),
                ..Default::default()
            },
        )
        .unwrap();
        // ...a removed Guild install must disappear...
        let gone = root.join(".agents/skills/old-skill");
        std::fs::create_dir_all(gone.join("agents")).unwrap();
        std::fs::write(gone.join("SKILL.md"), "gone").unwrap();
        registry_client::write_sidecar(
            &gone,
            &SkillProvenance {
                source: "registry".into(),
                slug: "old-skill".into(),
                sync_workspaces: [("https://guild.example.test".into(), "hash".into())].into(),
                ..Default::default()
            },
        )
        .unwrap();
        // ...and a user-created dir without a sidecar must survive.
        let user = root.join(".agents/skills/user-skill");
        std::fs::create_dir_all(&user).unwrap();
        std::fs::write(user.join("SKILL.md"), "mine").unwrap();

        let fetched_url = fetched.clone();
        let res = sync(
            &payload,
            "https://guild.example.test",
            move |url: String| {
                let seen = fetched_url.clone();
                let bytes = bytes.clone();
                async move {
                    seen.lock().unwrap().push(url.clone());
                    if url.contains("demo-skill") {
                        Ok(bytes)
                    } else {
                        Err(format!("unexpected url {url}"))
                    }
                }
            },
            &root,
        )
        .await
        .unwrap();

        let dir = root.join(".agents/skills/demo-skill");
        assert_eq!(
            std::fs::read_to_string(dir.join("SKILL.md")).unwrap(),
            format!("---\nname: demo-skill\ndescription: t\n---\ntwo")
        );
        assert!(
            sidecar_of(&dir).is_some_and(|s| s.contains("slug: demo-skill")),
            "installed dir carries the provenance sidecar"
        );
        // The payload's provenance lands in the sidecar, so the agent can
        // name the publisher from the machine's own index.
        let sidecar = sidecar_of(&dir).unwrap();
        assert!(sidecar.contains("publisher: Dana Levi"), "{sidecar}");
        assert!(
            sidecar.contains("published_at: 2026-05-12T09:00:00Z"),
            "{sidecar}"
        );
        assert!(!root.join(".agents/skills/old-skill").exists());
        assert!(user.join("SKILL.md").exists(), "user dir untouched");
        let seen = fetched.lock().unwrap();
        assert_eq!(seen.len(), 1, "only the desired entry is fetched");
        assert!(seen[0].contains("demo-skill"));
        assert_eq!(res["updated"], serde_json::json!(["demo-skill"]));
        assert_eq!(res["removed"], serde_json::json!(["old-skill"]));
        let _ = std::fs::remove_dir_all(&root);
    }

    /// The empty list is the converge frame: every Guild-managed dir goes,
    /// user dirs stay.
    #[tokio::test]
    async fn empty_payload_removes_managed_dirs_and_keeps_user_dirs() {
        let root = temp_root("empty");
        let managed = root.join(".agents/skills/pushed-skill");
        std::fs::create_dir_all(managed.join("agents")).unwrap();
        std::fs::write(managed.join("SKILL.md"), "x").unwrap();
        registry_client::write_sidecar(
            &managed,
            &SkillProvenance {
                source: "registry".into(),
                slug: "pushed-skill".into(),
                sync_workspaces: [("https://guild.example.test".into(), "hash".into())].into(),
                ..Default::default()
            },
        )
        .unwrap();
        let user = root.join(".agents/skills/local-skill");
        std::fs::create_dir_all(&user).unwrap();
        std::fs::write(user.join("SKILL.md"), "mine").unwrap();
        let res = sync(
            &serde_json::json!({"skills": []}),
            "https://guild.example.test",
            |_url: String| async { Err::<Vec<u8>, String>("nothing to fetch".into()) },
            &root,
        )
        .await
        .unwrap();
        assert!(!managed.exists());
        assert!(user.exists());
        assert_eq!(res["updated"], serde_json::json!([]));
        assert_eq!(res["removed"], serde_json::json!(["pushed-skill"]));
        let _ = std::fs::remove_dir_all(&root);
    }

    /// A hash mismatch fails that one entry (and leaves the old tree
    /// intact) without failing the whole op.
    #[tokio::test]
    async fn sha_mismatch_fails_the_entry_without_touching_the_installed_dir() {
        let root = temp_root("sha");
        let bytes = test_bundle("demo-skill", "good");
        let old = root.join(".agents/skills/demo-skill");
        std::fs::create_dir_all(old.join("agents")).unwrap();
        std::fs::write(old.join("SKILL.md"), "old").unwrap();
        registry_client::write_sidecar(
            &old,
            &SkillProvenance {
                source: "registry".into(),
                ..Default::default()
            },
        )
        .unwrap();
        let payload = serde_json::json!({"skills": [
            {"slug": "demo-skill", "version": "v2", "bundle_sha256": sha(b"other"), "url": "u"}
        ]});
        let res = sync(
            &payload,
            "https://guild.example.test",
            |_: String| async { Ok(bytes.clone()) },
            &root,
        )
        .await
        .unwrap();
        let failed = res["failed"].as_array().unwrap();
        assert_eq!(failed.len(), 1, "the bad entry is isolated: {res}");
        assert_eq!(failed[0]["slug"], "demo-skill");
        assert!(failed[0]["error"]
            .as_str()
            .is_some_and(|e| e.contains("sha256 mismatch")));
        assert_eq!(
            std::fs::read_to_string(old.join("SKILL.md")).unwrap(),
            "old",
            "failed entry keeps the previous install"
        );
        let _ = std::fs::remove_dir_all(&root);
    }

    /// One bad entry never wedges converge: the good entries still install,
    /// absent slugs still get removed, and the failed list names the bad
    /// entry instead of failing the whole op.
    #[tokio::test]
    async fn one_bad_entry_does_not_block_good_installs_or_removals() {
        let root = temp_root("isolate");
        let good_bytes = test_bundle("good-skill", "fresh");
        // A previously synced skill no longer in the payload must be removed
        // even though another entry fails...
        let gone = root.join(".agents/skills/gone-skill");
        std::fs::create_dir_all(gone.join("agents")).unwrap();
        std::fs::write(gone.join("SKILL.md"), "gone").unwrap();
        registry_client::write_sidecar(
            &gone,
            &SkillProvenance {
                source: "registry".into(),
                slug: "gone-skill".into(),
                sync_workspaces: [("https://guild.example.test".into(), "hash".into())].into(),
                ..Default::default()
            },
        )
        .unwrap();
        // ...and a user dir without a sidecar must survive the failed entry.
        let user = root.join(".agents/skills/user-skill");
        std::fs::create_dir_all(&user).unwrap();
        std::fs::write(user.join("SKILL.md"), "mine").unwrap();
        let payload = serde_json::json!({"skills": [
            {"slug": "good-skill", "version": "v2", "bundle_sha256": sha(&good_bytes), "url": "u-good"},
            {"slug": "bad-skill", "version": "v1", "bundle_sha256": sha(b"corrupt"), "url": "u-bad"}
        ]});
        let res = sync(
            &payload,
            "https://guild.example.test",
            |_: String| async { Ok(good_bytes.clone()) },
            &root,
        )
        .await
        .unwrap();
        assert_eq!(res["updated"], serde_json::json!(["good-skill"]));
        assert_eq!(res["removed"], serde_json::json!(["gone-skill"]));
        let failed = res["failed"].as_array().unwrap();
        assert_eq!(failed.len(), 1, "only the bad entry fails: {res}");
        assert_eq!(failed[0]["slug"], "bad-skill");
        assert!(failed[0]["error"]
            .as_str()
            .is_some_and(|e| e.contains("sha256 mismatch")));
        assert_eq!(
            std::fs::read_to_string(root.join(".agents/skills/good-skill/SKILL.md")).unwrap(),
            "---\nname: good-skill\ndescription: t\n---\nfresh"
        );
        assert!(
            !gone.exists(),
            "removal phase runs despite the failed entry"
        );
        assert!(user.join("SKILL.md").exists(), "user dir untouched");
        let _ = std::fs::remove_dir_all(&root);
    }

    #[tokio::test]
    async fn sync_preserves_unmanaged_published_and_unattributed_skill_directories() {
        let root = temp_root("local");
        let slug = "local-skill";
        let dir = root.join(".agents/skills").join(slug);
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("SKILL.md"), "local").unwrap();
        std::fs::write(dir.join("notes.txt"), "authored").unwrap();
        let bundle = test_bundle(slug, "registry");
        let incoming = serde_json::json!({"skills": [{"slug": slug, "url": "fixture", "bundle_sha256": sha(&bundle)}]});
        for sidecar in [None, Some(false), Some(true)] {
            if let Some(published) = sidecar {
                registry_client::write_sidecar(
                    &dir,
                    &SkillProvenance {
                        source: "registry".into(),
                        slug: slug.into(),
                        published_by_me: published,
                        ..Default::default()
                    },
                )
                .unwrap();
            }
            let result = sync(
                &incoming,
                "https://first.example.test",
                |_| async { Ok(bundle.clone()) },
                &root,
            )
            .await
            .unwrap();
            assert_eq!(result["failed"][0]["slug"], slug);
            assert_eq!(
                std::fs::read_to_string(dir.join("notes.txt")).unwrap(),
                "authored"
            );
            assert_eq!(
                std::fs::read_to_string(dir.join("SKILL.md")).unwrap(),
                "local"
            );
        }
        std::fs::remove_dir_all(root).unwrap();
    }

    #[tokio::test]
    async fn concurrent_workspaces_share_matching_pins_and_preserve_conflicting_installs() {
        let root = temp_root("shared");
        let slug = "shared-skill";
        let dir = root.join(".agents/skills").join(slug);
        let a = "https://first.example.test";
        let b = "https://second.example.test";
        let first = test_bundle(slug, "first");
        let second = test_bundle(slug, "second");
        let pins = |bytes: &[u8]| serde_json::json!({"skills": [{"slug": slug, "url": "fixture", "bundle_sha256": sha(bytes)}]});
        let initial = pins(&first);
        let updated = pins(&second);
        let clear = serde_json::json!({"skills": []});
        let (one, two) = tokio::join!(
            sync(&initial, a, |_| async { Ok(first.clone()) }, &root),
            sync(&initial, b, |_| async { Ok(first.clone()) }, &root),
        );
        assert_eq!(one.unwrap()["updated"][0], slug);
        assert_eq!(two.unwrap()["updated"][0], slug);
        assert_eq!(
            registry_client::read_sidecar(&dir)
                .unwrap()
                .sync_workspaces
                .len(),
            2
        );
        let conflict = sync(&updated, a, |_| async { Ok(second.clone()) }, &root)
            .await
            .unwrap();
        assert_eq!(conflict["failed"][0]["slug"], slug);
        assert!(std::fs::read_to_string(dir.join("SKILL.md"))
            .unwrap()
            .ends_with("first"));
        let agreement = sync(&updated, b, |_| async { Ok(second.clone()) }, &root)
            .await
            .unwrap();
        assert_eq!(agreement["updated"][0], slug);
        assert!(std::fs::read_to_string(dir.join("SKILL.md"))
            .unwrap()
            .ends_with("second"));
        sync(&clear, b, |_| async { unreachable!() }, &root)
            .await
            .unwrap();
        assert!(dir.is_dir());
        let owners = registry_client::read_sidecar(&dir).unwrap().sync_workspaces;
        assert_eq!(owners.keys().collect::<Vec<_>>(), [a]);
        sync(&clear, a, |_| async { unreachable!() }, &root)
            .await
            .unwrap();
        assert!(!dir.exists());
        std::fs::remove_dir_all(root).unwrap();
    }

    /// A hostile slug (path escape, mixed case, dots) never reaches the
    /// fetcher or the filesystem — it becomes an isolated failed entry.
    #[tokio::test]
    async fn traversal_and_bad_slugs_are_isolated_failures() {
        let root = temp_root("slug");
        for slug in ["../escape", "a/b", "UPPER", "a.b", "", "."] {
            let payload = serde_json::json!({"skills": [
                {"slug": slug, "version": "v1", "bundle_sha256": "0", "url": "u"}
            ]});
            let res = sync(
                &payload,
                "https://guild.example.test",
                |_: String| async { Err::<Vec<u8>, String>("fetcher must not be called".into()) },
                &root,
            )
            .await
            .unwrap();
            let failed = res["failed"].as_array().unwrap();
            assert_eq!(failed.len(), 1, "slug {slug:?} must fail its entry");
            assert_eq!(failed[0]["slug"], slug);
            assert_eq!(res["updated"], serde_json::json!([]));
        }
        assert!(!root.join(".agents/skills/escape").exists());
        let _ = std::fs::remove_dir_all(&root);
    }
}
