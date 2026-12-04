//! Shell tool: run a command in the project dir (default policy: ask).
//!
//! WSL self-heal: WSL's interop binfmt (`WSLInterop` in binfmt_misc) goes
//! missing on systemd distros (microsoft/WSL#8843 family — wiped at boot by
//! systemd's binfmt_misc mount dance and not re-registered, and reaped
//! again by WSL's own session lifecycle). When the entry is absent, the
//! login-shell session (`bash -lc`) bootstrap dies with exit 127 and a
//! dash-style ENOEXEC fallback error ("…/wsl.exe: 1: MZ: not found") —
//! while non-login direct execs (`--exec base64 …`) still work. The shell
//! tool detects that exact signature, re-registers the entry via a root
//! non-login exec (which works precisely because it skips the broken
//! bootstrap), and retries the command once.

use super::{resolve_scoped, truncate, Tool, ToolFailure, ToolOutcome, MAX_MODEL_OUTPUT};
#[cfg(windows)]
use crate::sync::LockExt;
use async_trait::async_trait;
use protocol::api::ToolSpec;
use serde_json::Value;
use std::path::{Path, PathBuf};
use std::time::Duration;

pub struct RunCommand;

const DEFAULT_TIMEOUT_MS: u64 = 30_000;
const MAX_TIMEOUT_MS: u64 = 300_000;

// Retain at most this much per pipe while continuing to drain the child.
const MAX_PIPE_BYTES: usize = 64 * 1024;

// Where the complete output of a call lands once it passes the retained
// window. Inside the working folder, so `read_file` can open it: the file
// tools are scoped to the workspace, and a path outside it would be a
// pointer nothing can follow.
const FULL_OUTPUT_DIR: &str = ".guild/full-output";

/// Names one full-output file per call. The machine runs tool calls
/// concurrently, so the name needs a component that two calls in the same
/// millisecond never share.
static SPILL_SEQ: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// The caller's spill thresholds: past either one, the call writes its file.
#[derive(Clone, Copy)]
struct SpillLimits {
    bytes: usize,
    lines: usize,
}

impl SpillLimits {
    /// No file at any size — a caller that asked for none.
    #[cfg(test)]
    const NONE: Self = Self {
        bytes: usize::MAX,
        lines: usize::MAX,
    };
}

const STREAM_NAMES: [&str; 2] = ["stdout", "stderr"];

/// The complete output of one call, written while the command runs.
///
/// Inside the thresholds nothing is written: each pipe keeps its own head,
/// which is all the model sees. Past them the call opens one file in the
/// working folder and both pipes append to it, with a section marker each
/// time the writer switches stream. Nothing is copied at the end, so a
/// command that finishes near its timeout still returns its result.
struct FullOutput {
    /// The folder, when it is inside the workspace. A path that escapes it is
    /// never written: the file tools could not read it anyway.
    dir: Option<PathBuf>,
    /// The path the result names, relative to the workspace so a Windows or
    /// WSL machine resolves it the same way a POSIX one does.
    path: PathBuf,
    limits: SpillLimits,
    state: tokio::sync::Mutex<FullOutputState>,
}

/// The bytes the result adds around the pipes: the exit-code line and up to
/// two section headers. The harness counts the formatted content, so the
/// spill decision counts it too.
const ENVELOPE_BYTES: usize = 64;
const ENVELOPE_LINES: usize = 3;

/// Turns the pipe's bytes into the text the result shows, keeping a partial
/// character until its remaining bytes arrive. The file then holds valid
/// UTF-8, which is what `read_file` opens.
#[derive(Default)]
struct Utf8Stream {
    carry: Vec<u8>,
}

impl Utf8Stream {
    fn push(&mut self, chunk: &[u8]) -> Vec<u8> {
        let mut buffer = std::mem::take(&mut self.carry);
        buffer.extend_from_slice(chunk);
        let mut out = Vec::with_capacity(buffer.len());
        let mut rest: &[u8] = &buffer;
        loop {
            match std::str::from_utf8(rest) {
                Ok(text) => {
                    out.extend_from_slice(text.as_bytes());
                    break;
                }
                Err(error) => {
                    let valid = error.valid_up_to();
                    out.extend_from_slice(&rest[..valid]);
                    match error.error_len() {
                        Some(len) => {
                            out.extend_from_slice("\u{FFFD}".as_bytes());
                            rest = &rest[valid + len..];
                        }
                        None => {
                            self.carry = rest[valid..].to_vec();
                            return out;
                        }
                    }
                }
            }
        }
        out
    }

    /// The tail of an incomplete character, as the result shows it: one
    /// replacement character, however many bytes the sequence left over.
    fn flush(&mut self) -> Vec<u8> {
        let mut out = Vec::new();
        if !self.carry.is_empty() {
            out.extend_from_slice("\u{FFFD}".as_bytes());
        }
        self.carry.clear();
        out
    }
}

#[derive(Default)]
struct FullOutputState {
    bytes: usize,
    newlines: usize,
    /// A pipe whose last chunk ended mid-line holds one open line.
    open_line: [bool; 2],
    /// The head, in arrival order: the stream and its bytes, held until the
    /// file opens so the file starts with what the model already saw.
    prefix: Vec<(usize, Vec<u8>)>,
    prefix_bytes: usize,
    file: Option<tokio::fs::File>,
    /// A failed write stops the file; the result is unaffected.
    broken: bool,
    /// One decoder per pipe: the result decodes each stream on its own, so a
    /// partial character in one is never completed by the other's bytes.
    decoders: [Utf8Stream; 2],
    /// The stream and the byte that last went into the file.
    last: Option<(usize, u8)>,
}

impl FullOutput {
    fn new(workdir: &Path, limits: SpillLimits) -> Self {
        let millis = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_millis())
            .unwrap_or(0);
        let seq = SPILL_SEQ.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        let name = format!("execute-{millis}-{}-{seq}.log", std::process::id());
        Self {
            dir: resolve_scoped(workdir, FULL_OUTPUT_DIR).ok(),
            path: Path::new(FULL_OUTPUT_DIR).join(name),
            limits,
            state: tokio::sync::Mutex::new(FullOutputState::default()),
        }
    }

    /// Adds one chunk of a stream. Writing the file is best effort: a
    /// failure leaves no pointer, and the call still answers.
    async fn push(&self, stream: usize, chunk: &[u8]) {
        let mut state = self.state.lock().await;
        state
            .push(stream, chunk, &self.limits, self.dir.as_deref(), &self.path)
            .await;
    }

    /// The path of the file, when one was written whole. A partial file is
    /// removed: a pointer to a corrupt log is worse than no pointer.
    async fn finish(&self) -> Option<String> {
        use tokio::io::AsyncWriteExt;
        let mut state = self.state.lock().await;
        let mut whole = !state.broken;
        // A tail is part of the result: it counts toward the thresholds and
        // can be what opens the file.
        for stream in 0..2 {
            let tail = state.decoders[stream].flush();
            if !tail.is_empty() {
                state
                    .push(stream, &tail, &self.limits, self.dir.as_deref(), &self.path)
                    .await;
            }
        }
        whole &= !state.broken;
        if let Some(file) = &mut state.file {
            whole &= file.flush().await.is_ok();
        }
        if !whole {
            state.file = None;
            if let Some(file) = self.file_path() {
                tokio::fs::remove_file(file).await.ok();
            }
            return None;
        }
        state.file.as_ref().map(|_| self.path.display().to_string())
    }

    /// Removes the file a failed run opened: no result names it, so nothing
    /// could read it and it would only fill the workspace. A cancelled open
    /// leaves the file on disk with no handle recorded, so remove the path
    /// whether or not the state holds a file.
    async fn abandon(&self) {
        let mut state = self.state.lock().await;
        state.file = None;
        if let Some(file) = self.file_path() {
            tokio::fs::remove_file(file).await.ok();
        }
    }

    /// The full-output file on disk: `path` is relative to the workspace,
    /// `dir` is already the folder inside it.
    fn file_path(&self) -> Option<PathBuf> {
        self.dir
            .as_ref()
            .map(|dir| dir.join(self.path.file_name().unwrap_or_default()))
    }
}

impl FullOutputState {
    /// Adds one chunk of a stream: decodes it, counts the rendered text
    /// toward the thresholds, and writes it once the file is open.
    async fn push(
        &mut self,
        stream: usize,
        chunk: &[u8],
        limits: &SpillLimits,
        dir: Option<&Path>,
        path: &Path,
    ) {
        if self.broken {
            return;
        }
        // The result is text: an invalid byte becomes a replacement
        // character, three bytes wide. Count and write what the model will
        // receive, not what the pipe carried, or binary output passes the
        // threshold and arrives cut with no file to recover it.
        let text = self.decoders[stream].push(chunk);
        let chunk = text.as_slice();
        self.bytes += chunk.len();
        let newlines = chunk.iter().filter(|byte| **byte == b'\n').count();
        self.newlines += newlines;
        if !chunk.is_empty() {
            self.open_line[stream] = chunk.last() != Some(&b'\n');
        }
        // The result counts whole lines, and a pipe that stopped mid-line
        // still holds one: the caller cuts at a line boundary.
        let lines = self.newlines + self.open_line.iter().filter(|open| **open).count();
        let past =
            self.bytes + ENVELOPE_BYTES > limits.bytes || lines + ENVELOPE_LINES > limits.lines;
        // A head that would outgrow its window opens the file early: the
        // bytes past the window are exactly what the file is for.
        let overflow = self.prefix_bytes + chunk.len() > MAX_PIPE_BYTES;
        if self.file.is_none() && (past || overflow) {
            match dir {
                Some(dir) => {
                    if self.open(dir, path).await.is_err() {
                        self.broken = true;
                        return;
                    }
                }
                None => {
                    self.broken = true;
                    return;
                }
            }
        }
        match self.file.is_some() {
            true => {
                if self.append(stream, chunk).await.is_err() {
                    self.broken = true;
                }
            }
            false => {
                self.prefix.push((stream, chunk.to_vec()));
                self.prefix_bytes += chunk.len();
            }
        }
    }

    /// `dir` is the folder inside the workspace; `path` is the file name
    /// relative to the workspace root. Creating the file is synchronous so a
    /// cancelled call cannot leave a file behind with no handle recorded:
    /// `tokio::fs` runs its open on a blocking thread, which finishes after
    /// the future is dropped.
    async fn open(&mut self, dir: &Path, path: &Path) -> std::io::Result<()> {
        use std::io::Write;
        std::fs::create_dir_all(dir)?;
        // Keep the log out of `git status` in a project that is a repository,
        // without touching the user's own ignore rules. `create_new` refuses
        // an existing name, so a repository that ships this path as a symlink
        // cannot make the tool write through it.
        if let Ok(mut ignore) = std::fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(dir.join(".gitignore"))
        {
            ignore.write_all(b"*\n").ok();
        }
        let name = path.file_name().unwrap_or_default();
        self.file = Some(tokio::fs::File::from_std(
            std::fs::OpenOptions::new()
                .write(true)
                .create_new(true)
                .open(dir.join(name))?,
        ));
        self.last = None;
        let prefix = std::mem::take(&mut self.prefix);
        self.prefix_bytes = 0;
        for (stream, bytes) in &prefix {
            self.append(*stream, bytes).await?;
        }
        Ok(())
    }

    async fn append(&mut self, stream: usize, chunk: &[u8]) -> std::io::Result<()> {
        use tokio::io::AsyncWriteExt;
        let Some(file) = &mut self.file else {
            return Ok(());
        };
        if chunk.is_empty() {
            // A section with nothing in it is noise: a decoder holding a
            // partial character produces no text yet.
            return Ok(());
        }
        let switched = self.last.map(|(last, _)| last) != Some(stream);
        if switched {
            let ends_line = self.last.map(|(_, byte)| byte == b'\n').unwrap_or(true);
            if !ends_line {
                file.write_all(b"\n").await?;
            }
            file.write_all(format!("--- {} ---\n", STREAM_NAMES[stream]).as_bytes())
                .await?;
        }
        file.write_all(chunk).await?;
        self.last = Some((stream, *chunk.last().unwrap_or(&b'\n')));
        Ok(())
    }
}

/// Drains one pipe to the end, feeding the full-output file and keeping the
/// head the model sees.
async fn collect_pipe(
    mut pipe: impl tokio::io::AsyncRead + Unpin,
    stream: usize,
    output: &FullOutput,
) -> std::io::Result<Vec<u8>> {
    use tokio::io::AsyncReadExt;
    let mut kept = Vec::new();
    let mut buffer = [0u8; 8192];
    loop {
        let n = pipe.read(&mut buffer).await?;
        if n == 0 {
            break;
        }
        let chunk = &buffer[..n];
        output.push(stream, chunk).await;
        if kept.len() < MAX_PIPE_BYTES {
            let room = MAX_PIPE_BYTES - kept.len();
            kept.extend_from_slice(&chunk[..chunk.len().min(room)]);
        }
    }
    Ok(kept)
}

#[cfg(unix)]
struct ProcessTree(i32);
#[cfg(unix)]
impl Drop for ProcessTree {
    fn drop(&mut self) {
        // This execution owns a fresh process group; descendants retaining
        // the pipes must not survive timeout or cancellation of the future.
        unsafe {
            libc::kill(-self.0, libc::SIGKILL);
        }
    }
}

#[cfg(windows)]
struct ProcessTree(windows_sys::Win32::Foundation::HANDLE);
#[cfg(windows)]
unsafe impl Send for ProcessTree {}
#[cfg(windows)]
impl Drop for ProcessTree {
    fn drop(&mut self) {
        unsafe {
            windows_sys::Win32::Foundation::CloseHandle(self.0);
        }
    }
}

#[cfg(windows)]
fn process_tree(child: &tokio::process::Child) -> std::io::Result<ProcessTree> {
    use windows_sys::Win32::Foundation::{CloseHandle, INVALID_HANDLE_VALUE};
    use windows_sys::Win32::System::{Diagnostics::ToolHelp::*, JobObjects::*, Threading::*};
    unsafe {
        let job = CreateJobObjectW(std::ptr::null(), std::ptr::null());
        if job.is_null() {
            return Err(std::io::Error::last_os_error());
        }
        let guard = ProcessTree(job);
        let mut info: JOBOBJECT_EXTENDED_LIMIT_INFORMATION = std::mem::zeroed();
        info.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
        if SetInformationJobObject(
            job,
            JobObjectExtendedLimitInformation,
            &info as *const _ as *const _,
            std::mem::size_of_val(&info) as u32,
        ) == 0
            || AssignProcessToJobObject(job, child.raw_handle().unwrap() as _) == 0
        {
            return Err(std::io::Error::last_os_error());
        }
        // The child starts suspended, so it cannot create descendants before
        // joining the job. std/Tokio do not expose the primary thread handle.
        let snapshot = CreateToolhelp32Snapshot(TH32CS_SNAPTHREAD, 0);
        if snapshot == INVALID_HANDLE_VALUE {
            return Err(std::io::Error::last_os_error());
        }
        let resumed = (|| {
            let mut entry: THREADENTRY32 = std::mem::zeroed();
            entry.dwSize = std::mem::size_of::<THREADENTRY32>() as u32;
            let mut found = false;
            let mut next = Thread32First(snapshot, &mut entry);
            while next != 0 {
                if Some(entry.th32OwnerProcessID) == child.id() {
                    let thread = OpenThread(THREAD_SUSPEND_RESUME, 0, entry.th32ThreadID);
                    if thread.is_null() {
                        return Err(std::io::Error::last_os_error());
                    }
                    let result = ResumeThread(thread);
                    let error = std::io::Error::last_os_error();
                    CloseHandle(thread);
                    if result == u32::MAX {
                        return Err(error);
                    }
                    found = true;
                }
                next = Thread32Next(snapshot, &mut entry);
            }
            if !found {
                return Err(std::io::Error::other("suspended child thread not found"));
            }
            Ok(())
        })();
        CloseHandle(snapshot);
        resumed?;
        Ok(guard)
    }
}

async fn run_bounded(
    cmd: &mut tokio::process::Command,
    timeout_ms: u64,
    output: &FullOutput,
) -> Result<std::process::Output, ToolFailure> {
    #[cfg(unix)]
    cmd.process_group(0);
    #[cfg(windows)]
    cmd.creation_flags(
        windows_sys::Win32::System::Threading::CREATE_SUSPENDED
            | windows_sys::Win32::System::Threading::CREATE_NO_WINDOW,
    );
    let mut child = cmd
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::piped())
        .kill_on_drop(true)
        .spawn()
        .map_err(|e| ToolFailure::Execution(format!("spawn failed: {e}")))?;
    #[cfg(unix)]
    let tree = ProcessTree(child.id().expect("spawned child id") as i32);
    #[cfg(windows)]
    let tree = process_tree(&child)
        .map_err(|e| ToolFailure::Execution(format!("process job failed: {e}")))?;
    let stdout = child.stdout.take().expect("piped stdout");
    let stderr = child.stderr.take().expect("piped stderr");
    let result = tokio::time::timeout(Duration::from_millis(timeout_ms), async {
        let out = collect_pipe(stdout, 0, output);
        let err = collect_pipe(stderr, 1, output);
        let (status, stdout, stderr) = tokio::join!(child.wait(), out, err);
        Ok::<_, std::io::Error>((status?, stdout?, stderr?))
    })
    .await;
    drop(tree);
    match result {
        Ok(Ok((status, stdout, stderr))) => Ok(std::process::Output {
            status,
            stdout,
            stderr,
        }),
        Ok(Err(e)) => {
            let _ = child.kill().await;
            Err(ToolFailure::Execution(format!("wait failed: {e}")))
        }
        Err(_) => {
            let _ = child.kill().await;
            Err(ToolFailure::Execution(format!(
                "command timed out after {timeout_ms}ms"
            )))
        }
    }
}

/// The WSLInterop binfmt_misc registration. Matches what WSL itself writes
/// (magic `MZ`, interpreter `/init`, preserve-argv0 + fix-binary flags).
/// Proven sufficient on WSL 2.7.x: with this entry present, login-shell
/// sessions bootstrap again and the MZ failure disappears.
#[cfg(any(windows, test))]
const WSL_INTEROP_SPEC: &str = ":WSLInterop:M::MZ::/init:PF";

/// Heal rate limit: at most one interop heal per this interval, so a
/// persistently-broken distro cannot turn every execute into a heal storm.
#[cfg(windows)]
const WSL_HEAL_MIN_INTERVAL: Duration = Duration::from_secs(30);

#[cfg(windows)]
static LAST_WSL_HEAL: std::sync::LazyLock<std::sync::Mutex<Option<std::time::Instant>>> =
    std::sync::LazyLock::new(|| std::sync::Mutex::new(None));

/// The failure signature of a login-shell session whose WSL interop binfmt
/// is missing: exit 127 plus the shell's ENOEXEC fallback trying to run the
/// `wsl.exe` PE image as a script. Both real shapes name `wsl.exe` and put
/// `MZ` in the command-not-found slot — dash: `…/wsl.exe: 1: MZ: not
/// found`, bash: `…/wsl.exe: line 1: MZ: command not found`. A bare `MZ`
/// mention is NOT enough: a command that genuinely ran, exited 127, and
/// printed `MZ` must not trigger the retry (it would run twice).
#[cfg(any(windows, test))]
fn is_interop_enoexec(exit_code: Option<i32>, stderr: &str) -> bool {
    exit_code == Some(127)
        && stderr.contains("wsl.exe")
        && (stderr.contains("MZ: not found") || stderr.contains("MZ: command not found"))
}

/// Repair argv: `wsl.exe -d <d> -u root --exec sh -c '<script>'`. Deliberately
/// NON-login direct exec — that transport keeps working while interop is
/// broken, which is what makes the repair possible from the outside. The
/// script mounts binfmt_misc if needed and registers only when absent.
#[cfg(any(windows, test))]
fn wsl_heal_argv(distro: &str) -> Vec<String> {
    vec![
        "wsl.exe".to_string(),
        "-d".to_string(),
        distro.to_string(),
        "-u".to_string(),
        "root".to_string(),
        "--exec".to_string(),
        "sh".to_string(),
        "-c".to_string(),
        format!(
            "mountpoint -q /proc/sys/fs/binfmt_misc 2>/dev/null || mount -t binfmt_misc binfmt_misc /proc/sys/fs/binfmt_misc 2>/dev/null; test -e /proc/sys/fs/binfmt_misc/WSLInterop || echo '{WSL_INTEROP_SPEC}' > /proc/sys/fs/binfmt_misc/register"
        ),
    ]
}

/// WSL shell argv (spec §4): `wsl.exe -d <distro> --cd <inner> --exec bash
/// -lc <cmd>`. `--exec` hands the argv straight to bash — no intermediate
/// shell between wsl.exe and the wrapper; `-lc` loads the profile so the
/// distro's PATH (nvm/cargo/…) is present; the distro default user runs it
/// (never `-u`). `inner` is the Linux path from `workspace::to_inner`.
#[cfg(any(windows, test))]
fn wsl_shell_argv(distro: &str, inner: &str, command: &str) -> Vec<String> {
    vec![
        "wsl.exe".to_string(),
        "-d".to_string(),
        distro.to_string(),
        "--cd".to_string(),
        inner.to_string(),
        "--exec".to_string(),
        "bash".to_string(),
        "-lc".to_string(),
        command.to_string(),
    ]
}

/// Enforce the timeout inside the Linux namespace too: killing wsl.exe
/// alone does not reliably terminate its distro-side descendants.
#[cfg(windows)]
fn wsl_timed_shell_argv(distro: &str, inner: &str, command: &str, timeout_ms: u64) -> Vec<String> {
    let mut argv = wsl_shell_argv(distro, inner, command);
    argv.splice(
        6..6,
        [
            "timeout".into(),
            "--kill-after=1s".into(),
            format!("{}s", (timeout_ms as f64 / 1000.0).max(0.001)),
        ],
    );
    argv
}

/// A spawn-ready wsl.exe child with the desktop guards (no console window,
/// killed and reaped when the future is dropped).
#[cfg(windows)]
fn wsl_child(argv: &[String]) -> tokio::process::Command {
    const CREATE_NO_WINDOW: u32 = 0x0800_0000;
    let mut c = tokio::process::Command::new(&argv[0]);
    c.args(&argv[1..]);
    c.creation_flags(CREATE_NO_WINDOW);
    c
}

/// Re-register the WSLInterop binfmt entry as root. Returns true when a heal
/// was attempted and the repair exec reported success. Rate-limited.
#[cfg(windows)]
async fn wsl_heal_interop(distro: &str) -> bool {
    {
        let last = LAST_WSL_HEAL.guard();
        if let Some(t) = *last {
            if t.elapsed() < WSL_HEAL_MIN_INTERVAL {
                return false;
            }
        }
    }
    let argv = wsl_heal_argv(distro);
    let child = wsl_child(&argv)
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::piped())
        .kill_on_drop(true)
        .spawn();
    let ok = match child {
        Ok(child) => tokio::time::timeout(Duration::from_secs(10), child.wait_with_output())
            .await
            .ok()
            .and_then(|r| r.ok())
            .map(|o| o.status.success())
            .unwrap_or(false),
        Err(_) => false,
    };
    if ok {
        *LAST_WSL_HEAL.guard() = Some(std::time::Instant::now());
    }
    ok
}

#[async_trait]
impl Tool for RunCommand {
    fn spec(&self) -> ToolSpec {
        protocol::api::client_tool_spec("execute").expect("built-in execute spec")
    }

    async fn run(&self, workdir: &Path, args: Value) -> Result<ToolOutcome, ToolFailure> {
        let command = args["command"]
            .as_str()
            .ok_or_else(|| ToolFailure::InvalidInput("missing command".into()))?
            .to_string();
        let cwd: Option<PathBuf> = match args["cwd"].as_str() {
            Some(c) => Some(resolve_scoped(workdir, c)?),
            None => None,
        };
        let timeout_ms = args["timeout_ms"]
            .as_u64()
            .unwrap_or(DEFAULT_TIMEOUT_MS)
            .min(MAX_TIMEOUT_MS);

        // Shell selection: sh on Unix; on Windows cmd /c for native folders
        // and wsl.exe for `\\wsl.localhost\<d>\…` workdirs (this binary runs
        // on the user's desktop, not only on servers).
        #[cfg(unix)]
        let mut cmd = {
            let mut c = tokio::process::Command::new("sh");
            c.arg("-c").arg(&command);
            c.current_dir(cwd.as_deref().unwrap_or(workdir));
            c
        };
        // WSL context for the self-heal retry: (distro, inner cwd), present
        // only when this command runs through wsl.exe.
        #[cfg(windows)]
        let mut wsl_ctx: Option<(String, String)> = None;
        #[cfg(windows)]
        let mut cmd = {
            // The host is a GUI-subsystem process: without this, Windows
            // allocates a fresh console for each child (cmd.exe or wsl.exe)
            // and a window flashes on the user's desktop per command.
            const CREATE_NO_WINDOW: u32 = 0x0800_0000;
            use super::workspace::{self, WorkspaceKind};
            let mut c = match workspace::classify(workdir) {
                WorkspaceKind::Wsl { ref distro } => {
                    let base = workspace::to_inner(workdir).ok_or_else(|| {
                        ToolFailure::InvalidInput(format!("bad WSL workdir: {}", workdir.display()))
                    })?;
                    let cd = match &cwd {
                        Some(p) => workspace::to_inner(p).ok_or_else(|| {
                            ToolFailure::InvalidInput(format!("bad WSL cwd: {}", p.display()))
                        })?,
                        None => base,
                    };
                    let argv = wsl_timed_shell_argv(distro, &cd, &command, timeout_ms);
                    wsl_ctx = Some((distro.clone(), cd));
                    let mut w = tokio::process::Command::new(&argv[0]);
                    w.args(&argv[1..]);
                    w
                }
                _ => {
                    let mut w = tokio::process::Command::new("cmd");
                    // /d skips AutoRun; /s + the command as ONE raw quoted
                    // argument: `Command::arg`'s MSVC argv quoting turns `"`
                    // into `\"`, which cmd.exe does not unescape — any
                    // command containing double quotes was mangled.
                    w.args(["/d", "/s", "/c"]);
                    #[cfg(windows)]
                    {
                        w.raw_arg(format!("\"{command}\""));
                    }
                    #[cfg(not(windows))]
                    {
                        w.arg(&command);
                    }
                    w.current_dir(cwd.as_deref().unwrap_or(workdir));
                    w
                }
            };
            c.creation_flags(CREATE_NO_WINDOW);
            c
        };
        // The caller names the spill thresholds (`spill_after_bytes`,
        // `spill_after_lines`): the harness asks for values below its own
        // retained window, so the file exists whenever the window would cut
        // the output. A caller that names neither gets the model ceiling.
        let limits = SpillLimits {
            bytes: args["spill_after_bytes"]
                .as_u64()
                .map(|n| n as usize)
                .unwrap_or(MAX_MODEL_OUTPUT),
            lines: args["spill_after_lines"]
                .as_u64()
                .map(|n| n as usize)
                .unwrap_or(usize::MAX),
        };
        let sink = FullOutput::new(workdir, limits);
        let out = match run_bounded(&mut cmd, timeout_ms, &sink).await {
            Ok(out) => out,
            Err(error) => {
                sink.abandon().await;
                return Err(error);
            }
        };

        // WSL self-heal: on the interop-ENOEXEC signature, repair the binfmt
        // entry and run the command once more. The first attempt never ran
        // the command (its session bootstrap died before exec), so a retry
        // has no double-execution risk.
        #[cfg(windows)]
        let (out, healed, sink) = match &wsl_ctx {
            Some((distro, cd))
                if is_interop_enoexec(out.status.code(), &String::from_utf8_lossy(&out.stderr)) =>
            {
                if wsl_heal_interop(distro).await {
                    // The failed bootstrap wrote its own error into the sink.
                    // The retried command starts with a clean one, or a log
                    // would open on the bootstrap error alone.
                    sink.abandon().await;
                    let sink = FullOutput::new(workdir, limits);
                    let argv = wsl_timed_shell_argv(distro, cd, &command, timeout_ms);
                    match run_bounded(&mut wsl_child(&argv), timeout_ms, &sink).await {
                        Ok(retried) => (retried, true, sink),
                        Err(error) => {
                            sink.abandon().await;
                            return Err(error);
                        }
                    }
                } else {
                    (out, false, sink)
                }
            }
            _ => (out, false, sink),
        };
        #[cfg(not(windows))]
        let healed = false;

        let stdout = String::from_utf8_lossy(&out.stdout);
        let stderr = String::from_utf8_lossy(&out.stderr);
        let mut output = format!("exit code: {}\n", out.status.code().unwrap_or(-1));
        if !stdout.is_empty() {
            output.push_str("--- stdout ---\n");
            output.push_str(&stdout);
        }
        if !stderr.is_empty() {
            output.push_str("--- stderr ---\n");
            output.push_str(&stderr);
        }
        let full_output = sink.finish().await;
        Ok(ToolOutcome {
            images: Vec::new(),
            output_for_model: truncate(output),
            meta: Some({
                let mut m = serde_json::json!({
                    "card": "terminal",
                    "exit_code": out.status.code().unwrap_or(-1),
                });
                if healed {
                    m["wsl_interop_healed"] = serde_json::json!(true);
                }
                if let Some(path) = &full_output {
                    m["full_output_path"] = serde_json::json!(path);
                }
                m
            }),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(unix)]
    #[tokio::test]
    async fn bounded_output_drains_both_pipes_and_timeout_kills_descendants() {
        let mut noisy = tokio::process::Command::new("sh");
        noisy.args([
            "-c",
            "head -c 300000 /dev/zero; head -c 300000 /dev/zero >&2",
        ]);
        let dir = std::env::temp_dir().join(format!("guild-spill-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let sink = FullOutput::new(
            &dir,
            SpillLimits {
                bytes: MAX_PIPE_BYTES,
                lines: usize::MAX,
            },
        );
        let out = run_bounded(&mut noisy, 5000, &sink).await.unwrap();
        assert!(out.stdout.len() <= MAX_PIPE_BYTES);
        assert!(out.stderr.len() <= MAX_PIPE_BYTES);
        let path = sink.finish().await.expect("a full-output file");
        let body = std::fs::read_to_string(dir.join(&path)).unwrap();
        assert!(body.starts_with("--- stdout ---\n"));
        assert!(
            body.contains("\n--- stderr ---\n"),
            "each stream is delimited"
        );
        assert!(
            body.len() > 600_000,
            "both streams are complete: {}",
            body.len()
        );
        std::fs::remove_dir_all(&dir).ok();
        let marker = std::env::temp_dir().join(format!("guild-timeout-{}", uuid::Uuid::now_v7()));
        let mut cmd = tokio::process::Command::new("sh");
        cmd.arg("-c").arg(format!(
            "(sleep 0.3; echo survived > '{}') & wait",
            marker.display()
        ));
        let quiet = FullOutput::new(&dir, SpillLimits::NONE);
        assert!(run_bounded(&mut cmd, 80, &quiet).await.is_err());
        tokio::time::sleep(Duration::from_millis(400)).await;
        assert!(!marker.exists(), "descendant survived timeout");
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn execute_writes_the_full_output_inside_the_workspace() {
        let dir = std::env::temp_dir().join(format!("guild-full-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let args = serde_json::json!({
            "command": "yes hello | head -n 20000",
            "spill_after_bytes": 4096,
        });
        let outcome = RunCommand.run(&dir, args).await.unwrap();
        let path = outcome.meta.as_ref().unwrap()["full_output_path"]
            .as_str()
            .expect("full_output_path in the meta")
            .to_string();
        // Relative to the workspace, so a Windows or WSL machine resolves it.
        assert!(
            path.starts_with(".guild/full-output/"),
            "unexpected path: {path}"
        );
        let file = dir.join(&path);
        assert!(file.exists(), "the file is in the workspace: {path}");
        // The log stays out of a project's `git status`.
        let ignore = std::fs::read_to_string(dir.join(FULL_OUTPUT_DIR).join(".gitignore")).unwrap();
        assert_eq!(ignore, "*\n");
        let body = std::fs::read_to_string(&file).unwrap();
        assert!(
            body.starts_with("--- stdout ---\n"),
            "the file opens with the first stream"
        );
        assert!(
            body.len() > 100_000,
            "the file holds every byte: {}",
            body.len()
        );
        // The model's own view stays inside the window.
        assert!(outcome.output_for_model.len() <= MAX_MODEL_OUTPUT + 16);
        std::fs::remove_dir_all(&dir).ok();
    }

    /// A call that spills and then fails names no file, so the file must not
    /// stay in the workspace.
    #[cfg(unix)]
    #[tokio::test]
    async fn a_failed_run_removes_the_full_output_file() {
        let dir = std::env::temp_dir().join(format!("guild-fail-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let args = serde_json::json!({
            "command": "yes hello | head -n 20000; sleep 5",
            "spill_after_bytes": 4096,
            "timeout_ms": 300,
        });
        let failed = RunCommand.run(&dir, args).await;
        assert!(failed.is_err(), "the call times out");
        let logs: Vec<_> = std::fs::read_dir(dir.join(FULL_OUTPUT_DIR))
            .map(|entries| {
                entries
                    .filter_map(|entry| entry.ok())
                    .map(|entry| entry.file_name().to_string_lossy().into_owned())
                    .filter(|name| name.ends_with(".log"))
                    .collect()
            })
            .unwrap_or_default();
        assert!(logs.is_empty(), "no full-output file survives: {logs:?}");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// A tail is part of the result: it counts, and it can be what opens the
    /// file.
    #[tokio::test]
    async fn a_tail_counts_toward_the_threshold() {
        let dir = std::env::temp_dir().join(format!("guild-tail-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let sink = FullOutput::new(
            &dir,
            SpillLimits {
                bytes: usize::MAX,
                lines: 3,
            },
        );
        // No text yet, so nothing counts during the pushes. Each pipe's tail
        // becomes one replacement character and one open line.
        sink.push(0, b"\xe4\xb8").await;
        sink.push(1, b"\xe4\xb8").await;
        let path = sink.finish().await.expect("the tails open the file");
        let body = std::fs::read_to_string(dir.join(path)).unwrap();
        assert_eq!(body.matches('\u{FFFD}').count(), 2, "{body:?}");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// Each pipe decodes on its own: a partial character in one is never
    /// completed by the other's bytes, and its tail flushes under its own
    /// stream as one replacement character.
    #[tokio::test]
    async fn each_pipe_decodes_on_its_own() {
        let dir = std::env::temp_dir().join(format!("guild-two-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let sink = FullOutput::new(
            &dir,
            SpillLimits {
                bytes: 1,
                lines: usize::MAX,
            },
        );
        sink.push(0, b"\xe4\xb8").await;
        sink.push(1, b"\xad").await;
        let path = sink.finish().await.expect("a file");
        let body = std::fs::read_to_string(dir.join(path)).unwrap();
        assert!(
            !body.contains('\u{4e2d}'),
            "the streams are not joined: {body:?}"
        );
        assert_eq!(body.matches('\u{FFFD}').count(), 2, "{body:?}");
        assert!(body.contains("--- stderr ---\n\u{FFFD}"), "{body:?}");
        assert!(body.contains("--- stdout ---\n\u{FFFD}"), "{body:?}");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// The file holds the text the result shows, so `read_file` opens it —
    /// binary bytes and all — and a character split across chunks survives.
    #[cfg(unix)]
    #[tokio::test]
    async fn the_file_holds_valid_utf8() {
        let dir = std::env::temp_dir().join(format!("guild-utf8-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let args = serde_json::json!({
            "command": "head -c 100 /dev/zero | tr '\\0' '\\377'",
            "spill_after_bytes": 10,
        });
        let outcome = RunCommand.run(&dir, args).await.unwrap();
        let path = outcome.meta.as_ref().unwrap()["full_output_path"]
            .as_str()
            .expect("a file");
        let body = std::fs::read_to_string(dir.join(path)).expect("valid UTF-8");
        assert!(body.contains('\u{FFFD}'));
        std::fs::remove_dir_all(&dir).ok();
    }

    /// A three-byte character split across chunks is written whole, not as
    /// replacement characters.
    #[tokio::test]
    async fn a_split_character_survives_the_file() {
        let dir = std::env::temp_dir().join(format!("guild-split-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let sink = FullOutput::new(
            &dir,
            SpillLimits {
                bytes: 1,
                lines: usize::MAX,
            },
        );
        sink.push(0, b"\xe4\xb8").await;
        sink.push(0, b"\xad").await;
        let path = sink.finish().await.expect("a file");
        let body = std::fs::read_to_string(dir.join(path)).unwrap();
        assert!(
            body.ends_with('\u{4e2d}'),
            "the character is whole: {body:?}"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// Binary output is text once rendered: every invalid byte becomes a
    /// three-byte replacement character. The threshold counts that.
    #[cfg(unix)]
    #[tokio::test]
    async fn execute_counts_the_rendered_size_of_binary_output() {
        let dir = std::env::temp_dir().join(format!("guild-bin-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        // 1000 raw bytes, 3000 rendered bytes.
        let args = serde_json::json!({
            "command": "head -c 1000 /dev/zero | tr '\\0' '\\377'",
            "spill_after_bytes": 2000,
        });
        let outcome = RunCommand.run(&dir, args).await.unwrap();
        assert!(
            outcome
                .meta
                .as_ref()
                .unwrap()
                .get("full_output_path")
                .is_some(),
            "3000 rendered bytes pass a 2000-byte threshold"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// A pipe that stopped mid-line still holds that line, whichever pipe
    /// writes next.
    #[cfg(unix)]
    #[tokio::test]
    async fn execute_counts_an_open_line_across_streams() {
        let dir = std::env::temp_dir().join(format!("guild-open-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let args = serde_json::json!({
            "command": "printf oops >&2; printf 'ok\\n'",
            "spill_after_lines": 4,
        });
        let outcome = RunCommand.run(&dir, args).await.unwrap();
        assert!(
            outcome
                .meta
                .as_ref()
                .unwrap()
                .get("full_output_path")
                .is_some(),
            "five lines pass a four-line threshold"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// A repository can ship `.guild/full-output/.gitignore` as a symlink.
    /// The tool must not write through it.
    #[cfg(unix)]
    #[tokio::test]
    async fn a_symlinked_ignore_file_is_left_alone() {
        let base = std::env::temp_dir().join(format!("guild-link-{}", uuid::Uuid::now_v7()));
        let dir = base.join("project");
        let outside = base.join("outside");
        std::fs::create_dir_all(dir.join(FULL_OUTPUT_DIR)).unwrap();
        std::fs::create_dir_all(&outside).unwrap();
        let victim = outside.join("notes.txt");
        std::fs::write(&victim, "keep me").unwrap();
        std::os::unix::fs::symlink(&victim, dir.join(FULL_OUTPUT_DIR).join(".gitignore")).unwrap();
        let args = serde_json::json!({ "command": "echo hi", "spill_after_bytes": 4 });
        let outcome = RunCommand.run(&dir, args).await.unwrap();
        assert!(outcome
            .meta
            .as_ref()
            .unwrap()
            .get("full_output_path")
            .is_some());
        assert_eq!(std::fs::read_to_string(&victim).unwrap(), "keep me");
        std::fs::remove_dir_all(&base).ok();
    }

    /// The result adds an exit-code line and section headers around the
    /// pipes, and the harness counts the whole thing. A call whose pipes sit
    /// just under the threshold must still write its file.
    #[cfg(unix)]
    #[tokio::test]
    async fn execute_counts_the_envelope_in_the_threshold() {
        let dir = std::env::temp_dir().join(format!("guild-env-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        // "exit code: 0\n--- stdout ---\nhi\n" is 30 bytes; the pipe holds 3.
        let args = serde_json::json!({ "command": "echo hi", "spill_after_bytes": 10 });
        let outcome = RunCommand.run(&dir, args).await.unwrap();
        let path = outcome.meta.as_ref().unwrap()["full_output_path"]
            .as_str()
            .expect("the formatted result passes the threshold");
        assert!(std::fs::read_to_string(dir.join(path))
            .unwrap()
            .contains("hi"));
        std::fs::remove_dir_all(&dir).ok();
    }

    /// The head keeps arrival order: a log that groups the streams is not the
    /// output the command produced.
    #[tokio::test]
    async fn the_head_keeps_arrival_order_across_streams() {
        let dir = std::env::temp_dir().join(format!("guild-order-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let sink = FullOutput::new(
            &dir,
            SpillLimits {
                bytes: 6,
                lines: usize::MAX,
            },
        );
        // Two chunks before the threshold crosses, one after.
        sink.push(0, b"one").await;
        sink.push(1, b"two").await;
        sink.push(0, b"three").await;
        let path = sink.finish().await.expect("a file");
        let body = std::fs::read_to_string(dir.join(&path)).unwrap();
        assert_eq!(
            body,
            "--- stdout ---\none\n--- stderr ---\ntwo\n--- stdout ---\nthree"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// A log that failed to write whole is not advertised.
    #[tokio::test]
    async fn a_broken_file_leaves_no_pointer() {
        let dir = std::env::temp_dir().join(format!("guild-broken-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let sink = FullOutput::new(
            &dir,
            SpillLimits {
                bytes: 1,
                lines: usize::MAX,
            },
        );
        sink.push(0, b"x").await;
        let path = sink.finish().await.expect("a file");
        {
            let mut state = sink.state.lock().await;
            state.broken = true;
        }
        assert!(sink.finish().await.is_none(), "no pointer to a partial log");
        assert!(
            !std::fs::exists(path).unwrap(),
            "the partial file is removed"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn execute_spills_on_lines_below_the_byte_threshold() {
        let dir = std::env::temp_dir().join(format!("guild-lines-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        // 5000 short lines: far under the byte threshold, past the line one.
        let args = serde_json::json!({
            "command": "seq 1 5000",
            "spill_after_bytes": 1_000_000,
            "spill_after_lines": 100,
        });
        let outcome = RunCommand.run(&dir, args).await.unwrap();
        let path = outcome.meta.as_ref().unwrap()["full_output_path"]
            .as_str()
            .expect("full_output_path in the meta");
        let body = std::fs::read_to_string(dir.join(path)).unwrap();
        assert!(body.contains("\n5000\n"), "every line is in the file");
        assert!(body.len() < 1_000_000);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn execute_keeps_a_small_output_inline_with_no_file() {
        let dir = std::env::temp_dir().join(format!("guild-small-{}", uuid::Uuid::now_v7()));
        std::fs::create_dir_all(&dir).unwrap();
        let args = serde_json::json!({ "command": "echo hi" });
        let outcome = RunCommand.run(&dir, args).await.unwrap();
        assert!(outcome.output_for_model.contains("hi"));
        assert!(outcome
            .meta
            .as_ref()
            .unwrap()
            .get("full_output_path")
            .is_none());
        assert!(!dir.join(FULL_OUTPUT_DIR).exists());
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn interop_enoexec_signature() {
        assert!(is_interop_enoexec(
            Some(127),
            "/mnt/c/Users/e/AppData/Local/Microsoft/WindowsApps/wsl.exe: 1: MZ: not found\n"
        ));
        assert!(is_interop_enoexec(
            Some(127),
            "/mnt/c/.../wsl.exe: line 1: MZ: command not found\n"
        ));
        // Not the interop signature: wrong exit code, no wsl.exe/MZ pairing,
        // a plain command-not-found, or a command that ran and merely
        // printed MZ in its own output.
        assert!(!is_interop_enoexec(Some(0), "MZ"));
        assert!(!is_interop_enoexec(Some(2), "MZ missing"));
        assert!(!is_interop_enoexec(
            Some(127),
            "bash: foo: command not found"
        ));
        assert!(!is_interop_enoexec(
            Some(127),
            "MZ file header checked — tool exited 127 on its own"
        ));
        assert!(!is_interop_enoexec(
            Some(127),
            "wsl.exe: 1: mkfs: not found\nMZ somewhere else"
        ));
    }

    #[test]
    fn wsl_heal_argv_shape() {
        let argv = wsl_heal_argv("archlinux");
        assert_eq!(
            &argv[..6],
            &["wsl.exe", "-d", "archlinux", "-u", "root", "--exec"]
        );
        assert_eq!(&argv[6..8], &["sh", "-c"]);
        let script = &argv[8];
        // Registers only when absent; the spec travels quoted.
        assert!(script.starts_with("mountpoint -q /proc/sys/fs/binfmt_misc"));
        assert!(script.contains("test -e /proc/sys/fs/binfmt_misc/WSLInterop || echo '"));
        assert!(script.contains(WSL_INTEROP_SPEC));
        // Never a login shell: the heal must work while the login bootstrap
        // itself is broken.
        assert!(!script.contains("-lc"));
    }

    #[test]
    fn wsl_shell_argv_shape() {
        assert_eq!(
            wsl_shell_argv("Ubuntu", "/home/me/proj", "ls -la"),
            vec![
                "wsl.exe",
                "-d",
                "Ubuntu",
                "--cd",
                "/home/me/proj",
                "--exec",
                "bash",
                "-lc",
                "ls -la",
            ]
        );
    }

    #[test]
    fn wsl_shell_argv_keeps_command_verbatim() {
        // The command travels as a single argv element — quotes and all;
        // nothing between wsl.exe and bash escapes it.
        let argv = wsl_shell_argv("Ubuntu", "/w", r#"echo "a b" && ls 'x'"#);
        assert_eq!(argv.last().unwrap(), r#"echo "a b" && ls 'x'"#);
    }

    #[test]
    fn wsl_shell_argv_paths_with_spaces_and_quotes() {
        let argv = wsl_shell_argv("Debian", "/home/o'brien/note two", "pwd");
        assert_eq!(&argv[2], "Debian");
        assert_eq!(&argv[4], "/home/o'brien/note two");
        assert_eq!(&argv[6], "bash");
        assert_eq!(&argv[7], "-lc");
    }
}
