//! Registry client: publish and install over the cloud API (spec §4.4).

use crate::cloud::{CloudClient, CloudError};
use anyhow::Context as _;
use guild_core::registry::{self, BundleManifest};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;
use std::path::{Path, PathBuf};

pub struct PublishResult {
    pub slug: String,
    pub version: String,
}

/// Packs `source_dir` and publishes it to the org registry.
/// kind=skill requires SKILL.md; kind=mcp|integration packs the dir as-is
/// with a synthesized manifest.
pub async fn publish(
    cloud: &CloudClient,
    kind: &str,
    source_dir: &Path,
    version: &str,
) -> Result<PublishResult, CloudError> {
    let slug = source_dir
        .file_name()
        .map(|n| n.to_string_lossy().into_owned())
        .ok_or_else(|| CloudError::Request("source dir has no name".into()))?;
    let (bytes, manifest) = if kind == "skill" {
        registry::pack_skill(source_dir, version)
            .map_err(|e| CloudError::Request(format!("pack failed: {e}")))?
    } else {
        let manifest = BundleManifest {
            kind: kind.into(),
            slug: slug.clone(),
            version: version.into(),
            description: String::new(),
            dependencies: vec![],
            ..Default::default()
        };
        let bytes = registry::pack(source_dir, &manifest)
            .map_err(|e| CloudError::Request(format!("pack failed: {e}")))?;
        (bytes, manifest)
    };
    let bundle_hash = format!("sha256:{}", hex::encode(Sha256::digest(&bytes)));
    let url = format!(
        "{}/api/v1/registry/{kind}?slug={}&version={}",
        cloud.base_url.trim_end_matches('/'),
        urlencode(&manifest.slug),
        urlencode(&manifest.version),
    );
    let resp = cloud
        .http_pub()
        .post(&url)
        .bearer_auth(&cloud.token)
        .header("content-type", "application/gzip")
        .body(bytes)
        .send()
        .await?;
    let resp = CloudClient::check(resp).await?;
    let v: serde_json::Value = resp
        .json()
        .await
        .map_err(|e| CloudError::Request(e.to_string()))?;
    if kind == "skill" {
        stamp_publish_sidecar(
            source_dir,
            &manifest,
            &bundle_hash,
            v["slug"].as_str().unwrap_or("").to_string(),
            v["version"].as_str().unwrap_or("").to_string(),
        );
    }
    Ok(PublishResult {
        slug: v["slug"].as_str().unwrap_or("").into(),
        version: v["version"].as_str().unwrap_or("").into(),
    })
}

/// Writes the provenance sidecar after a successful skill publish so the
/// source dir is linked to its registry identity (skills design §5).
fn stamp_publish_sidecar(
    source_dir: &Path,
    manifest: &BundleManifest,
    bundle_hash: &str,
    slug: String,
    version: String,
) {
    let p = SkillProvenance {
        source: "registry".into(),
        slug: if slug.is_empty() {
            manifest.slug.clone()
        } else {
            slug
        },
        version: if version.is_empty() {
            manifest.version.clone()
        } else {
            version
        },
        published_by_me: true,
        review_status: "pending".into(),
        installed_at: chrono::Utc::now().to_rfc3339(),
        published_at: chrono::Utc::now().to_rfc3339(),
        bundle_hash: bundle_hash.into(),
        ..Default::default()
    };
    if let Err(e) = crate::registry_client::write_sidecar(source_dir, &p) {
        eprintln!("[guild] failed to write {SIDECAR_REL}: {e}");
    }
}

/// A skill's install dir, `<root>/.agents/skills/<slug>`: the root is the
/// project dir (repo scope, required) or, with `global`, the home skill
/// scope the fleet sync converges (`fs_bridge::skills_home`). The slug is
/// validated before it touches a path.
pub fn skill_dir(
    project_dir: Option<&Path>,
    slug: &str,
    global: bool,
) -> Result<PathBuf, CloudError> {
    if !valid_slug(slug) {
        return Err(CloudError::Request(format!("invalid skill slug {slug:?}")));
    }
    let root = if global {
        crate::fs_bridge::skills_home()
    } else {
        project_dir
            .ok_or_else(|| {
                CloudError::Request("missing project_dir for a project-scope skill".into())
            })?
            .to_path_buf()
    };
    Ok(root.join(".agents").join("skills").join(slug))
}

/// Installs the latest approved version (or a pinned one) of a skill into
/// the shared `.agents/skills/{slug}/` dir — repo scope by default, the
/// user's home scope with `global = true` (skills design §4). Writes the
/// provenance sidecar from the bundle manifest.
pub async fn install_skill(
    cloud: &CloudClient,
    project_dir: Option<&Path>,
    slug: &str,
    version: Option<&str>,
    global: bool,
    publisher: &str,
) -> Result<crate::registry_client::SkillEntry, CloudError> {
    let dest = skill_dir(project_dir, slug, global)?;
    let base = cloud.base_url.trim_end_matches('/');
    let version = match version {
        Some(v) => v.to_string(),
        None => {
            // resolve latest approved
            let resp = cloud
                .http_pub()
                .get(format!("{base}/api/v1/registry/skill"))
                .bearer_auth(&cloud.token)
                .send()
                .await?;
            let resp = CloudClient::check(resp).await?;
            let v: serde_json::Value = resp
                .json()
                .await
                .map_err(|e| CloudError::Request(e.to_string()))?;
            let items = v["items"]
                .as_array()
                .ok_or_else(|| CloudError::Request("bad items response".into()))?;
            let item = items
                .iter()
                .find(|i| i["slug"].as_str() == Some(slug))
                .ok_or_else(|| CloudError::Request(format!("no such registry item: {slug}")))?;
            if item["review_status"].as_str() != Some("approved") {
                return Err(CloudError::Request(format!("{slug} is not approved yet")));
            }
            item["latest_version"]
                .as_str()
                .ok_or_else(|| CloudError::Request("item has no versions".into()))?
                .to_string()
        }
    };
    let url = format!(
        "{base}/api/v1/registry/skill/{}/{version}/bundle",
        urlencode(slug)
    );
    let resp = cloud
        .http_pub()
        .get(&url)
        .bearer_auth(&cloud.token)
        .send()
        .await?;
    let resp = CloudClient::check(resp).await?;
    let bytes = resp
        .bytes()
        .await
        .map_err(|e| CloudError::Request(e.to_string()))?;
    let bundle_hash = format!("sha256:{}", hex::encode(Sha256::digest(&bytes)));
    let publisher = publisher.to_string();
    let manifest = install_bundle(bytes.to_vec(), dest.clone(), move |manifest| {
        SkillProvenance {
            source: "registry".into(),
            slug: manifest.slug.clone(),
            version: manifest.version.clone(),
            review_status: "approved".into(),
            publisher,
            installed_at: chrono::Utc::now().to_rfc3339(),
            bundle_hash,
            ..Default::default()
        }
    })
    .await
    .map_err(CloudError::Request)?;
    Ok(crate::registry_client::SkillEntry {
        name: manifest.slug,
        description: manifest.description,
        path: dest.join("SKILL.md"),
    })
}

/// Slug charset for skill dirs: lowercase alphanumerics, `-`, `_` (the
/// registry manifest charset) — a path-escape slug never reaches the
/// filesystem.
pub fn valid_slug(slug: &str) -> bool {
    !slug.is_empty()
        && slug.len() <= 128
        && slug
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-' || b == b'_')
}

/// Serializes Guild mutations of the shared skills directory across processes.
/// Closing the file releases the OS lock, including after process termination.
pub(super) fn lock_skills(parent: &Path) -> anyhow::Result<std::fs::File> {
    std::fs::create_dir_all(parent)?;
    let lock = std::fs::OpenOptions::new()
        .read(true)
        .write(true)
        .create(true)
        .truncate(false)
        .open(parent.join(".guild-skills.lock"))?;
    lock.lock()?;
    Ok(lock)
}

/// Installs one skill bundle as `dest` (`<skills dir>/<slug>`), on the
/// blocking pool: extract into a staging sibling, write the provenance
/// sidecar (built from the bundle manifest) into staging, move the
/// previous install aside, rename staging into place, and drop the
/// previous install. Any failure removes staging and restores the previous
/// install, so the dir is never torn down or a mixed old/new tree, and an
/// installed dir always carries provenance. Returns the bundle manifest.
pub async fn install_bundle(
    bytes: Vec<u8>,
    dest: PathBuf,
    provenance: impl FnOnce(&BundleManifest) -> SkillProvenance + Send + 'static,
) -> Result<BundleManifest, String> {
    install_reserved_bundle(bytes, dest, None, provenance).await
}

pub(super) async fn install_reserved_bundle(
    bytes: Vec<u8>,
    dest: PathBuf,
    generation: Option<uuid::Uuid>,
    provenance: impl FnOnce(&BundleManifest) -> SkillProvenance + Send + 'static,
) -> Result<BundleManifest, String> {
    let slug = dest
        .file_name()
        .map(|n| n.to_string_lossy().into_owned())
        .unwrap_or_default();
    if !valid_slug(&slug) {
        return Err(format!("invalid skill slug {slug:?}"));
    }
    tokio::task::spawn_blocking(move || {
        let parent = dest.parent().ok_or("skill dir has no parent")?;
        std::fs::create_dir_all(parent).map_err(|e| format!("{slug}: {e}"))?;
        let nonce = uuid::Uuid::now_v7().simple();
        let staging = parent.join(format!(".{slug}-staging-{nonce}"));
        let result = (|| -> anyhow::Result<BundleManifest> {
            let manifest = registry::extract(&bytes, &staging).context("extract failed")?;
            anyhow::ensure!(manifest.kind == "skill" && manifest.slug == slug, "unexpected skill bundle identity");
            let mut next = provenance(&manifest);
            let _lock = lock_skills(parent)?;
            if let Some(generation) = generation {
                let owner = next.sync_workspaces.keys().next().context("missing workspace owner")?;
                crate::skill_sync::ensure_current(parent, owner, generation)?;
            }
            let moved_old = match std::fs::symlink_metadata(&dest) {
                Ok(meta) => {
                    anyhow::ensure!(meta.is_dir(), "refusing to replace a non-directory skill");
                    true
                }
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => false,
                Err(e) => return Err(e.into()),
            };
            if moved_old {
                let mut old = installed_provenance(&dest, &slug)?;
                if next.sync_workspaces.is_empty() {
                    anyhow::ensure!(old.sync_workspaces.is_empty(), "skill is managed by workspace sync");
                } else {
                    anyhow::ensure!(!old.sync_workspaces.is_empty(),
                        "existing skill has no workspace owner; resolve the local install before syncing");
                    old.sync_workspaces.append(&mut next.sync_workspaces);
                    let agrees = old.sync_workspaces.values().all(|hash| hash == &next.bundle_hash);
                    if !agrees || old.bundle_hash == next.bundle_hash {
                        if !agrees && old.bundle_hash != next.bundle_hash {
                            retain_candidate(&dest, &staging, &next)?;
                        }
                        write_sidecar(&dest, &old)?;
                        prune_pending(&dest, &old)?;
                        anyhow::ensure!(agrees, "workspaces request different bundles for this skill");
                        return Ok(manifest);
                    }
                    next.sync_workspaces = old.sync_workspaces;
                }
            }
            write_sidecar(&staging, &next).context("sidecar write failed")?;
            activate_bundle(&staging, &dest, moved_old)?;
            prune_pending(&dest, &next)?;
            Ok(manifest)
        })();
        let _ = std::fs::remove_dir_all(&staging);
        result.map_err(|e| format!("{slug}: {e}"))
    })
    .await
    .map_err(|e| format!("skill install task failed: {e}"))?
}

/// Replace an installed tree under the shared directory lock. A failed rename
/// preserves both the current installation and the candidate.
fn activate_bundle(candidate: &Path, dest: &Path, moved_old: bool) -> anyhow::Result<()> {
    let previous = dest.with_file_name(format!(".guild-previous-{}", uuid::Uuid::now_v7()));
    if moved_old {
        std::fs::rename(dest, &previous).context("moving previous install failed")?;
    }
    if let Err(e) = std::fs::rename(candidate, dest) {
        if moved_old {
            std::fs::rename(&previous, dest).context("restoring previous install failed")?;
        }
        return Err(e).context("install failed");
    }
    if moved_old {
        if let Err(error) = std::fs::remove_dir_all(previous) {
            crate::trace!("skill backup cleanup failed: {error}");
        }
    }
    Ok(())
}

fn pending_dir(dest: &Path) -> PathBuf {
    dest.with_file_name(format!(
        ".guild-pins-{}",
        dest.file_name().unwrap_or_default().to_string_lossy()
    ))
}

fn pending_bundle(dest: &Path, hash: &str) -> anyhow::Result<PathBuf> {
    let digest = hash
        .strip_prefix("sha256:")
        .context("invalid bundle hash")?;
    anyhow::ensure!(
        digest.len() == 64 && digest.bytes().all(|b| b.is_ascii_hexdigit()),
        "invalid bundle hash"
    );
    let parent = pending_dir(dest);
    match parent.symlink_metadata() {
        Ok(meta) => anyhow::ensure!(meta.is_dir(), "invalid pending skill directory"),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => return Err(e.into()),
    }
    Ok(parent.join(digest))
}

fn retain_candidate(dest: &Path, staging: &Path, next: &SkillProvenance) -> anyhow::Result<()> {
    let pending = pending_bundle(dest, &next.bundle_hash)?;
    if pending.try_exists()? {
        let cached = installed_provenance(&pending, &next.slug)?;
        anyhow::ensure!(
            cached.bundle_hash == next.bundle_hash,
            "unexpected pending bundle"
        );
    } else {
        write_sidecar(staging, next)?;
        std::fs::create_dir_all(pending_dir(dest))?;
        std::fs::rename(staging, pending)?;
    }
    Ok(())
}

/// Retain only verified candidates still requested by a workspace.
fn prune_pending(dest: &Path, p: &SkillProvenance) -> anyhow::Result<()> {
    let pending = pending_dir(dest);
    match pending.symlink_metadata() {
        Ok(meta) if !meta.is_dir() => return Ok(()),
        Ok(_) => {}
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(e) => return Err(e.into()),
    }
    let slug = dest
        .file_name()
        .and_then(|name| name.to_str())
        .context("invalid skill slug")?;
    let mut retained = false;
    for entry in std::fs::read_dir(&pending)? {
        let entry = entry?;
        let hash = format!("sha256:{}", entry.file_name().to_string_lossy());
        let ours = installed_provenance(&entry.path(), slug)
            .is_ok_and(|cached| cached.bundle_hash == hash);
        if !ours || (hash != p.bundle_hash && p.sync_workspaces.values().any(|pin| pin == &hash)) {
            retained = true;
        } else {
            std::fs::remove_dir_all(entry.path())?;
        }
    }
    if !retained {
        std::fs::remove_dir(pending)?;
    }
    Ok(())
}

/// Release a claim under the shared directory lock. If the remaining owners
/// now agree, promote their already verified candidate even when they are offline.
pub(super) fn release_pin(dest: &Path, p: SkillProvenance) -> anyhow::Result<bool> {
    let Some(hash) = p.sync_workspaces.values().next() else {
        std::fs::remove_dir_all(dest)?;
        prune_pending(dest, &p)?;
        return Ok(false);
    };
    if hash == &p.bundle_hash || p.sync_workspaces.values().any(|other| other != hash) {
        write_sidecar(dest, &p)?;
        prune_pending(dest, &p)?;
        return Ok(false);
    }
    let candidate = pending_bundle(dest, hash)?;
    if !candidate.try_exists()? {
        // A sidecar can predate the verified candidate. Let the remaining
        // owner's next sync install it without waiting for another release.
        write_sidecar(dest, &p)?;
        anyhow::bail!("pending bundle unavailable; remaining workspace must sync");
    }
    let mut next = installed_provenance(&candidate, &p.slug)?;
    anyhow::ensure!(&next.bundle_hash == hash, "pending bundle hash mismatch");
    next.sync_workspaces = p.sync_workspaces;
    write_sidecar(&candidate, &next)?;
    activate_bundle(&candidate, dest, true)?;
    prune_pending(dest, &next)?;
    Ok(true)
}

/// Removes a previously installed skill dir. Only dirs whose provenance
/// sidecar says `source: registry` may be removed — Guild never deletes
/// plain skill folders it did not install (they may be codex/pi-authored).
pub fn uninstall_skill(
    project_dir: Option<&Path>,
    slug: &str,
    global: bool,
) -> Result<(), CloudError> {
    let dest = skill_dir(project_dir, slug, global)?;
    let _lock = lock_skills(dest.parent().expect("skill directory parent"))
        .map_err(|e| CloudError::Request(e.to_string()))?;
    let provenance =
        installed_provenance(&dest, slug).map_err(|e| CloudError::Request(e.to_string()))?;
    if !provenance.sync_workspaces.is_empty() {
        return Err(CloudError::Request(
            "skill is managed by workspace sync".into(),
        ));
    }
    std::fs::remove_dir_all(&dest)
        .map_err(|e| CloudError::Request(format!("remove failed: {e}")))?;
    prune_pending(&dest, &SkillProvenance::default())
        .map_err(|e| CloudError::Request(e.to_string()))
}

/// A published source folder has a sidecar but belongs to its author.
pub(super) fn installed_provenance(dir: &Path, slug: &str) -> anyhow::Result<SkillProvenance> {
    let p = read_sidecar(dir)
        .with_context(|| format!("refusing to change {slug}: no install provenance"))?;
    anyhow::ensure!(
        p.source == "registry" && p.slug == slug && !p.published_by_me,
        "refusing to change {slug}: directory is not a Guild installation"
    );
    Ok(p)
}

fn urlencode(s: &str) -> String {
    let mut out = String::new();
    for b in s.bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => {
                out.push(b as char)
            }
            other => out.push_str(&format!("%{other:02X}")),
        }
    }
    out
}

// ---------- provenance sidecar + skill entries (registry-owned; discovery lives client-side — spec 2026-09-18 unification §3) ----------

#[derive(Debug, Clone)]
pub struct SkillEntry {
    pub name: String,
    pub description: String,
    /// Directory holding SKILL.md (the agent reads it with read_file).
    pub path: PathBuf,
}

pub fn parse_frontmatter(body: &str, fallback_name: &str) -> (String, String) {
    guild_core::registry::parse_frontmatter(body, fallback_name)
}

/// Provenance for one installed/published skill dir. Guild metadata never
/// enters SKILL.md; this rides beside it where other harnesses ignore it.
#[derive(Debug, Clone, Serialize, Deserialize, Default, PartialEq)]
pub struct SkillProvenance {
    /// registry | local
    pub source: String,
    pub slug: String,
    #[serde(default)]
    pub version: String,
    #[serde(default)]
    pub publisher: String,
    /// When the publisher pushed this version (RFC 3339); empty when the
    /// server did not send it.
    #[serde(default)]
    pub published_at: String,
    #[serde(default)]
    pub published_by_me: bool,
    #[serde(default)]
    pub review_status: String,
    #[serde(default)]
    pub installed_at: String,
    #[serde(default)]
    pub bundle_hash: String,
    /// Authenticated workspace key to desired bundle digest for Machine sync.
    #[serde(default)]
    pub sync_workspaces: BTreeMap<String, String>,
}

/// Sidecar path relative to the skill dir (single source of truth in
/// guild-core, which is what `pack` excludes).
pub use guild_core::registry::SIDECAR_REL;

/// Writes one YAML field per line. The workspace digest map uses JSON flow syntax.
pub fn write_sidecar(dir: &Path, p: &SkillProvenance) -> anyhow::Result<()> {
    let path = dir.join(SIDECAR_REL);
    std::fs::create_dir_all(path.parent().context("no sidecar parent")?)?;
    let body = format!(
        "source: {}\nslug: {}\nversion: {}\npublisher: {}\npublished_at: {}\npublished_by_me: {}\nreview_status: {}\ninstalled_at: {}\nbundle_hash: {}\nsync_workspaces: {}\n",
        p.source,
        p.slug,
        p.version,
        p.publisher,
        p.published_at,
        p.published_by_me,
        p.review_status,
        p.installed_at,
        p.bundle_hash,
        serde_json::to_string(&p.sync_workspaces)?,
    );
    let temp = path.with_file_name(format!(".guild-{}.tmp", uuid::Uuid::now_v7()));
    let result = std::fs::write(&temp, body).and_then(|()| std::fs::rename(&temp, path));
    if result.is_err() {
        let _ = std::fs::remove_file(temp);
    }
    Ok(result?)
}

/// Reads the sidecar; `None` when absent or unparsable (a dir without a
/// sidecar is a plain skill folder — never Guild-managed).
pub fn read_sidecar(dir: &Path) -> Option<SkillProvenance> {
    let sidecar = dir.join(SIDECAR_REL);
    if !dir.symlink_metadata().ok()?.is_dir()
        || !sidecar.parent()?.symlink_metadata().ok()?.is_dir()
        || !sidecar.symlink_metadata().ok()?.is_file()
    {
        return None;
    }
    Some(parse_sidecar(&std::fs::read_to_string(sidecar).ok()?))
}

/// Parses sidecar text (the flat `key: value` YAML write_sidecar emits).
/// Unknown keys are ignored and missing keys default, so a sidecar from an
/// older or newer machine still reads.
pub fn parse_sidecar(body: &str) -> SkillProvenance {
    let mut map: BTreeMap<String, String> = BTreeMap::new();
    for line in body.lines() {
        let Some((k, v)) = line.split_once(':') else {
            continue;
        };
        map.insert(k.trim().to_string(), v.trim().to_string());
    }
    let get = |k: &str| map.get(k).cloned().unwrap_or_default();
    SkillProvenance {
        source: get("source"),
        slug: get("slug"),
        version: get("version"),
        publisher: get("publisher"),
        published_at: get("published_at"),
        published_by_me: get("published_by_me") == "true",
        review_status: get("review_status"),
        installed_at: get("installed_at"),
        bundle_hash: get("bundle_hash"),
        sync_workspaces: serde_json::from_str(&get("sync_workspaces")).unwrap_or_default(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn bundle(dir: &Path, slug: &str, body: &str) -> Vec<u8> {
        let src = dir.join("src").join(slug);
        std::fs::create_dir_all(&src).unwrap();
        std::fs::write(
            src.join("SKILL.md"),
            format!("---\nname: {slug}\ndescription: t\n---\n{body}"),
        )
        .unwrap();
        registry::pack_skill(&src, "v1").unwrap().0
    }

    /// A good bundle replaces the install whole (sidecar included); a
    /// corrupt bundle or a path-escape slug leaves the previous install
    /// and no staging debris behind.
    #[tokio::test]
    async fn install_bundle_swaps_whole_and_rolls_back_on_failure() {
        let dir = std::env::temp_dir().join(format!("guild-install-{}", uuid::Uuid::now_v7()));
        let skills = dir.join("skills");
        let dest = skills.join("demo");
        let prov = |_: &BundleManifest| SkillProvenance {
            source: "registry".into(),
            slug: "demo".into(),
            ..Default::default()
        };
        install_bundle(bundle(&dir, "demo", "ONE"), dest.clone(), prov)
            .await
            .unwrap();
        install_bundle(bundle(&dir, "demo", "TWO"), dest.clone(), prov)
            .await
            .unwrap();
        assert!(std::fs::read_to_string(dest.join("SKILL.md"))
            .unwrap()
            .contains("TWO"));
        assert!(read_sidecar(&dest).is_some());

        let err = install_bundle(b"not a bundle".to_vec(), dest.clone(), prov)
            .await
            .unwrap_err();
        assert!(err.contains("extract failed"), "{err}");
        assert!(std::fs::read_to_string(dest.join("SKILL.md"))
            .unwrap()
            .contains("TWO"));
        let debris: Vec<_> = std::fs::read_dir(&skills)
            .unwrap()
            .flatten()
            .map(|e| e.file_name())
            .filter(|n| n != "demo" && n != ".guild-skills.lock")
            .collect();
        assert!(debris.is_empty(), "{debris:?}");

        let escape = install_bundle(bundle(&dir, "x", "X"), skills.join(".."), prov).await;
        assert!(escape.is_err());
        let _ = std::fs::remove_dir_all(&dir);
    }
}
