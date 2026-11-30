//! Native engine identity shared by the daemon and the clients that attach to it.
use sha2::{Digest, Sha256};
use std::path::Path;
use std::process::Command;

fn git(args: &[&str]) -> Option<String> {
    let output = Command::new("git").args(args).output().ok()?;
    output
        .status
        .success()
        .then(|| String::from_utf8_lossy(&output.stdout).trim().to_owned())
}

fn hash_path(hash: &mut Sha256, path: &Path) {
    if path.is_dir() {
        let mut entries: Vec<_> = std::fs::read_dir(path)
            .expect("read engine source directory")
            .map(|entry| entry.expect("read engine source entry").path())
            .collect();
        entries.sort();
        for entry in entries {
            hash_path(hash, &entry);
        }
    } else {
        let bytes = std::fs::read(path).expect("read engine build input");
        hash.update(path.to_string_lossy().replace('\\', "/").as_bytes());
        hash.update([0]);
        hash.update((bytes.len() as u64).to_be_bytes());
        hash.update(bytes);
    }
}

fn main() {
    let mut hash = Sha256::new();
    for input in [
        "src",
        "build.rs",
        "Cargo.toml",
        "../app-server/src",
        "../app-server/Cargo.toml",
        "../guild-core/src",
        "../guild-core/Cargo.toml",
        "../../Cargo.toml",
        "../../Cargo.lock",
    ] {
        println!("cargo:rerun-if-changed={input}");
        hash_path(&mut hash, Path::new(input));
    }
    // Worktrees have their own HEAD, while a branch tip can live in the common refs directory.
    for reference in [
        Some("HEAD".into()),
        git(&["symbolic-ref", "-q", "HEAD"]),
        Some("packed-refs".into()),
    ]
    .into_iter()
    .flatten()
    {
        if let Some(path) = git(&["rev-parse", "--git-path", &reference]) {
            let path = Path::new(&path);
            if path.exists() {
                println!("cargo:rerun-if-changed={}", path.display());
            } else if reference.starts_with("refs/") {
                // A packed branch becomes a loose ref on its next commit.
                if let Some(parent) = path.ancestors().find(|ancestor| ancestor.is_dir()) {
                    println!("cargo:rerun-if-changed={}", parent.display());
                }
            }
        }
    }
    if let Some(commit) = git(&["rev-parse", "--verify", "HEAD"]) {
        hash.update(commit.as_bytes());
    }
    println!("cargo:rustc-env=GUILD_BUILD_ID={:x}", hash.finalize());
}
