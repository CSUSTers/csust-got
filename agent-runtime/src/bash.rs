use crate::{
    AppState, BashRequest, BashResponse, BashSandboxMode, RuntimeError,
    cgroup::CommandIdentity,
    exec::{ExecTarget, SupervisorError},
    identity::{RuntimeIdentity, command_jail_root},
    runtime_env,
    workspace_fs::{
        VirtualTarget, is_dotenv_component, join_virtual_path, namespace_workspace,
        open_skills_dir_nofollow, open_skills_root_nofollow, open_workspace_dir_nofollow,
        open_workspace_namespace_nofollow, reject_skills_dotenv, resolve_virtual_target,
        workspace_host_path, workspace_relative_path,
    },
};
use cap_fs_ext::DirExt as _;
use std::{
    ffi::OsString,
    io,
    path::{Path, PathBuf},
    time::{Duration, Instant},
};
use tokio::fs;

const MAX_SKILLS_DOTENV_SCAN_DEPTH: usize = 16;

struct BashCallerDrop {
    sender: Option<tokio::sync::watch::Sender<bool>>,
}

impl BashCallerDrop {
    fn disarm(&mut self) {
        self.sender.take();
    }
}

impl Drop for BashCallerDrop {
    fn drop(&mut self) {
        if let Some(sender) = self.sender.take() {
            sender.send_replace(true);
        }
    }
}

pub(crate) async fn run_bash(
    state: &AppState,
    req: &BashRequest,
    runtime_identity: &RuntimeIdentity,
    use_lease: tokio::sync::OwnedRwLockReadGuard<()>,
) -> Result<BashResponse, RuntimeError> {
    let (caller_drop_sender, caller_drop_receiver) = tokio::sync::watch::channel(false);
    let mut caller_drop = BashCallerDrop {
        sender: Some(caller_drop_sender),
    };
    let owner = tokio::spawn(run_bash_owner(
        state.clone(),
        req.clone(),
        runtime_identity.clone(),
        use_lease,
        caller_drop_receiver,
    ));
    let result = owner
        .await
        .map_err(|error| RuntimeError::internal(format!("bash command owner failed: {error}")))?;
    caller_drop.disarm();
    result
}

async fn run_bash_owner(
    state: AppState,
    req: BashRequest,
    runtime_identity: RuntimeIdentity,
    use_lease: tokio::sync::OwnedRwLockReadGuard<()>,
    caller_drop: tokio::sync::watch::Receiver<bool>,
) -> Result<BashResponse, RuntimeError> {
    let _use_lease = use_lease;
    if caller_dropped(&caller_drop) {
        return Err(RuntimeError::bad_request("command canceled"));
    }
    if req.command.trim().is_empty() {
        return Err(RuntimeError::bad_request("command is empty"));
    }
    let environment = runtime_env::resolve_environment(
        req.bash_env_version,
        &req.env,
        &req.skill_env,
        &state.skill_snapshot,
        state.fetch_proxy.shell_environment(),
    )
    .map_err(|error| RuntimeError::bad_request(error.to_string()))?;
    let supervisor = state.command_supervisor.as_ref().ok_or_else(|| {
        RuntimeError::unavailable("bash unavailable: cgroup v2 delegation is not ready")
    })?;
    if !state.bash_health.is_ready() {
        return Err(RuntimeError::unavailable(state.bash_health.reason()));
    }

    let (cwd, virtual_cwd) = prepare_bash_cwd(&state, &req, &runtime_identity).await?;
    if caller_dropped(&caller_drop) {
        return Err(RuntimeError::bad_request("command canceled"));
    }

    let timeout_duration = parse_timeout(&req.timeout)
        .unwrap_or(state.command_timeout)
        .min(state.command_timeout);
    let started = Instant::now();
    let command_id = state
        .fetch_proxy
        .new_command_id()
        .map_err(|error| RuntimeError::internal(error.to_string()))?;
    let identity = CommandIdentity::new(
        runtime_identity.namespace(),
        runtime_identity.run_id(),
        &command_id,
    );
    let (target, cleanup_dir) = shell_exec_target(
        &state,
        &runtime_identity,
        &command_id,
        &req.command,
        &cwd,
        &virtual_cwd,
    )
    .await?;
    if caller_dropped(&caller_drop) {
        cleanup_unstarted_bash(cleanup_dir).await?;
        return Err(RuntimeError::bad_request("command canceled"));
    }
    let fetch_proxy = state.fetch_proxy.clone();
    let fetch_health = supervisor.health();
    let namespace = runtime_identity.namespace().to_string();
    let run_id = runtime_identity.run_id().to_string();
    let failed_start_cleanup = cleanup_dir.clone();
    let handle = match supervisor
        .start_command_with_launch(
            identity,
            target,
            move || {
                let binding = fetch_proxy
                    .bind_command(
                        &namespace,
                        &run_id,
                        command_id.clone(),
                        timeout_duration,
                        fetch_health,
                    )
                    .map_err(|error| error.to_string())?;
                binding
                    .into_launch(environment)
                    .map_err(|error| error.to_string())
            },
            timeout_duration,
            state.max_output_chars,
            cleanup_dir,
        )
        .await
    {
        Ok(handle) => handle,
        Err(error) => {
            if !error.preserves_cleanup_state()
                && let Some(directory) = failed_start_cleanup
            {
                let _ = fs::remove_dir_all(directory).await;
            }
            return Err(supervisor_runtime_error(error));
        }
    };
    #[cfg(test)]
    state
        .namespace_use_test_hooks
        .pause(
            crate::namespace_gate::Operation::Bash,
            crate::namespace_gate::Phase::BashCommandStarted,
        )
        .await;
    let output = handle.wait_or_caller_drop(caller_drop).await;
    #[cfg(test)]
    state
        .namespace_use_test_hooks
        .pause(
            crate::namespace_gate::Operation::Bash,
            crate::namespace_gate::Phase::BashWaitReturned,
        )
        .await;
    #[cfg(test)]
    {
        state
            .namespace_use_test_hooks
            .pause(
                crate::namespace_gate::Operation::Bash,
                crate::namespace_gate::Phase::BashCleanupCompleted,
            )
            .await;
        drop(_use_lease);
        state
            .namespace_use_test_hooks
            .pause(
                crate::namespace_gate::Operation::Bash,
                crate::namespace_gate::Phase::BashLeaseReleased,
            )
            .await;
    }
    let output = output.map_err(supervisor_runtime_error)?;
    let duration_ms = started.elapsed().as_millis();
    Ok(BashResponse {
        bash_env_version: runtime_env::BASH_ENV_VERSION,
        exit_code: output.exit_code,
        truncated: output.truncated,
        stdout: output.stdout,
        stderr: output.stderr,
        duration_ms,
        error: String::new(),
    })
}

async fn prepare_bash_cwd(
    state: &AppState,
    req: &BashRequest,
    runtime_identity: &RuntimeIdentity,
) -> Result<(PathBuf, String), RuntimeError> {
    match resolve_virtual_target(state, &req.common, &req.common.cwd)? {
        VirtualTarget::Workspace(components) => {
            let workspace_root = state.workspace_root.clone();
            let namespace_key = runtime_identity.namespace_key().to_string();
            let host_cwd = workspace_host_path(state, &namespace_key, &components);
            let virtual_cwd =
                join_virtual_path("/workspace", &workspace_relative_path(&components));
            tokio::task::spawn_blocking(move || {
                open_workspace_dir_nofollow(&workspace_root, &namespace_key, &components, true)
                    .map(|_| ())
            })
            .await
            .map_err(|error| {
                RuntimeError::internal(format!("create cwd task failed: {error}"))
            })??;
            Ok((host_cwd, virtual_cwd))
        }
        VirtualTarget::Skills(components) => {
            reject_skills_dotenv(&components)?;
            let skills_root = state
                .skills_root
                .clone()
                .ok_or_else(|| RuntimeError::bad_request("skills root is disabled"))?;
            let relative = workspace_relative_path(&components);
            let host_cwd = skills_root.join(&relative);
            let virtual_cwd = join_virtual_path("/skills", &relative);
            tokio::task::spawn_blocking(move || {
                open_skills_dir_nofollow(&skills_root, &components).map(|_| ())
            })
            .await
            .map_err(|error| RuntimeError::internal(format!("check cwd task failed: {error}")))??;
            Ok((host_cwd, virtual_cwd))
        }
    }
}

fn caller_dropped(caller_drop: &tokio::sync::watch::Receiver<bool>) -> bool {
    *caller_drop.borrow()
}

async fn cleanup_unstarted_bash(cleanup_dir: Option<PathBuf>) -> Result<(), RuntimeError> {
    if let Some(directory) = cleanup_dir {
        fs::remove_dir_all(directory).await.map_err(|error| {
            RuntimeError::internal(format!("cleanup canceled command failed: {error}"))
        })?;
    }
    Ok(())
}

fn supervisor_runtime_error(error: SupervisorError) -> RuntimeError {
    if matches!(&error, SupervisorError::Spawn(message) if message == "runtime_env_exec_spec_limit")
    {
        RuntimeError::bad_request("runtime_env_exec_spec_limit")
    } else if error.is_timeout() {
        RuntimeError::bad_request("command timed out")
    } else if error.is_canceled() {
        RuntimeError::bad_request("command canceled")
    } else if error.is_unavailable() {
        RuntimeError::unavailable(error.to_string())
    } else {
        RuntimeError::internal(format!("command failed: {error}"))
    }
}

pub(crate) async fn shell_exec_target(
    state: &AppState,
    identity: &RuntimeIdentity,
    command_id: &str,
    command: &str,
    real_cwd: &Path,
    virtual_cwd: &str,
) -> Result<(ExecTarget, Option<PathBuf>), RuntimeError> {
    if cfg!(windows) {
        return Ok((
            ExecTarget {
                program: PathBuf::from("cmd"),
                args: vec!["/C".to_string(), command.to_string()],
                cwd: real_cwd.to_path_buf(),
            },
            None,
        ));
    }
    match state.bash_sandbox {
        BashSandboxMode::Proot => {
            sandboxed_shell_command(state, identity, command_id, command, virtual_cwd).await
        }
        #[cfg(test)]
        BashSandboxMode::None => Ok((
            ExecTarget {
                program: PathBuf::from("bash"),
                args: vec!["-lc".to_string(), command.to_string()],
                cwd: real_cwd.to_path_buf(),
            },
            None,
        )),
    }
}

async fn sandboxed_shell_command(
    state: &AppState,
    identity: &RuntimeIdentity,
    command_id: &str,
    command: &str,
    virtual_cwd: &str,
) -> Result<(ExecTarget, Option<PathBuf>), RuntimeError> {
    let jail_root = command_jail_root(&state.workspace_root, identity, command_id);
    let workspace_root = state.workspace_root.clone();
    let namespace_key = identity.namespace_key().to_string();
    let workspace = namespace_workspace(state, &namespace_key);
    let skills_root = state.skills_root.clone();
    let command = command.to_string();
    let virtual_cwd = virtual_cwd.to_string();

    tokio::task::spawn_blocking(move || {
        prepare_proot_target_blocking(
            jail_root,
            &workspace_root,
            &namespace_key,
            &workspace,
            skills_root.as_deref(),
            command,
            virtual_cwd,
        )
    })
    .await
    .map_err(|error| RuntimeError::internal(format!("prepare sandbox task failed: {error}")))?
}

fn prepare_proot_target_blocking(
    jail_root: PathBuf,
    workspace_root: &Path,
    namespace_key: &str,
    workspace: &Path,
    skills_root: Option<&Path>,
    command: String,
    virtual_cwd: String,
) -> Result<(ExecTarget, Option<PathBuf>), RuntimeError> {
    for dir in [
        "bin",
        "usr",
        "lib",
        "lib64",
        "etc",
        "workspace",
        "skills",
        "tmp",
        "dev",
    ] {
        std::fs::create_dir_all(jail_root.join(dir))
            .map_err(|e| RuntimeError::internal(format!("create sandbox root failed: {e}")))?;
    }
    let jail_dev_null = jail_root.join("dev/null");
    if std::fs::symlink_metadata(&jail_dev_null).is_err() {
        std::fs::write(&jail_dev_null, b"")
            .map_err(|e| RuntimeError::internal(format!("create sandbox null failed: {e}")))?;
    }

    open_workspace_namespace_nofollow(workspace_root, namespace_key, true)?;

    let mut target = ExecTarget {
        program: PathBuf::from("proot"),
        args: vec!["-r".to_string(), jail_root.to_string_lossy().into_owned()],
        cwd: PathBuf::from("/"),
    };
    add_proot_bind_arg(&mut target, Path::new("/bin"), "/bin");
    add_proot_bind_arg(&mut target, Path::new("/usr"), "/usr");
    add_proot_bind_arg(&mut target, Path::new("/lib"), "/lib");
    if Path::new("/lib64").exists() {
        add_proot_bind_arg(&mut target, Path::new("/lib64"), "/lib64");
    }
    add_proot_bind_arg(&mut target, Path::new("/etc"), "/etc");
    add_proot_bind_arg(&mut target, workspace, "/workspace");
    if let Some(skills_root) = skills_root
        && match std::fs::symlink_metadata(skills_root) {
            Ok(_) => true,
            Err(error) if error.kind() == io::ErrorKind::NotFound => false,
            Err(error) => {
                return Err(RuntimeError::internal(format!(
                    "inspect skills root failed: {error}"
                )));
            }
        }
    {
        add_proot_bind_arg(&mut target, skills_root, "/skills");
        let dotenv_masks = discover_skills_dotenv_paths(skills_root)?;
        let empty_dir_mask = jail_root.join(".empty-dotenv-mask");
        let mut created_empty_dir = false;
        for mask in dotenv_masks {
            let guest_path = join_virtual_path("/skills", &mask.rel);
            let mountpoint = jail_root.join("skills").join(&mask.rel);
            if mask.is_dir {
                if !created_empty_dir {
                    std::fs::create_dir_all(&empty_dir_mask).map_err(|e| {
                        RuntimeError::internal(format!("create skill mask dir failed: {e}"))
                    })?;
                    created_empty_dir = true;
                }
                std::fs::create_dir_all(&mountpoint).map_err(|e| {
                    RuntimeError::internal(format!("create skill mask mountpoint failed: {e}"))
                })?;
                add_proot_bind_arg(&mut target, &empty_dir_mask, &guest_path);
            } else if Path::new("/dev/null").exists() {
                if let Some(parent) = mountpoint.parent() {
                    std::fs::create_dir_all(parent).map_err(|e| {
                        RuntimeError::internal(format!("create skill mask parent failed: {e}"))
                    })?;
                }
                if std::fs::symlink_metadata(&mountpoint).is_err() {
                    std::fs::write(&mountpoint, b"").map_err(|e| {
                        RuntimeError::internal(format!("create skill mask file failed: {e}"))
                    })?;
                }
                add_proot_bind_arg(&mut target, Path::new("/dev/null"), &guest_path);
            }
        }
    }
    add_proot_bind_arg(&mut target, &jail_root.join("tmp"), "/tmp");
    if Path::new("/dev/null").exists() {
        add_proot_bind_arg(&mut target, Path::new("/dev/null"), "/dev/null");
    }
    target.args.extend([
        "-w".to_string(),
        virtual_cwd,
        "/bin/bash".to_string(),
        "-lc".to_string(),
        command,
    ]);
    Ok((target, Some(jail_root)))
}

fn add_proot_bind_arg(target: &mut ExecTarget, host: &Path, guest: &str) {
    target
        .args
        .extend(["-b".to_string(), format!("{}:{guest}", host.display())]);
}

#[derive(Debug, PartialEq, Eq, PartialOrd, Ord)]
struct SkillDotenvMask {
    rel: PathBuf,
    is_dir: bool,
}

fn discover_skills_dotenv_paths(skills_root: &Path) -> Result<Vec<SkillDotenvMask>, RuntimeError> {
    let root_dir = open_skills_root_nofollow(skills_root)?;
    struct Frame {
        dir: cap_std::fs::Dir,
        rel: PathBuf,
        depth: usize,
        subdirs: Vec<OsString>,
    }
    let mut found = Vec::new();
    let mut stack: Vec<Frame> = Vec::new();
    let mut current: Option<Result<(cap_std::fs::Dir, PathBuf, usize), RuntimeError>> =
        Some(Ok((root_dir, PathBuf::new(), 0_usize)));
    while let Some(next) = current.take().or_else(|| {
        while let Some(frame) = stack.last_mut() {
            let Some(name) = frame.subdirs.pop() else {
                stack.pop();
                continue;
            };
            let child_rel = frame.rel.join(&name);
            let child_depth = frame.depth + 1;
            let opened = frame.dir.open_dir_nofollow(Path::new(&name));
            if frame.subdirs.is_empty() {
                stack.pop();
            }
            match opened {
                Ok(child) => return Some(Ok((child, child_rel, child_depth))),
                Err(error) if error.kind() == io::ErrorKind::NotFound => continue,
                Err(error) => {
                    return Some(Err(RuntimeError::internal(format!(
                        "scan skills directory failed: {error}"
                    ))));
                }
            }
        }
        None
    }) {
        let (dir, rel, depth) = next?;
        let mut subdirs = Vec::new();
        {
            let entries = dir.entries().map_err(|error| {
                RuntimeError::internal(format!("read skills directory failed: {error}"))
            })?;
            for entry in entries {
                let entry = entry.map_err(|error| {
                    RuntimeError::internal(format!("read skills entry failed: {error}"))
                })?;
                let file_type = entry.file_type().map_err(|error| {
                    RuntimeError::internal(format!("inspect skills entry failed: {error}"))
                })?;
                let name = entry.file_name();
                if is_dotenv_component(&name) {
                    found.push(SkillDotenvMask {
                        rel: rel.join(&name),
                        is_dir: file_type.is_dir(),
                    });
                    continue;
                }
                if file_type.is_symlink() {
                    continue;
                }
                if file_type.is_dir() && depth < MAX_SKILLS_DOTENV_SCAN_DEPTH {
                    subdirs.push(name);
                }
            }
        }
        if !subdirs.is_empty() {
            subdirs.reverse();
            stack.push(Frame {
                dir,
                rel,
                depth,
                subdirs,
            });
        }
    }
    found.sort();
    Ok(found)
}

fn parse_timeout(raw: &str) -> Option<Duration> {
    let raw = raw.trim();
    if raw.is_empty() {
        return None;
    }
    if let Some(stripped) = raw.strip_suffix("ms") {
        return stripped.parse::<u64>().ok().map(Duration::from_millis);
    }
    if let Some(stripped) = raw.strip_suffix('s') {
        return stripped.parse::<u64>().ok().map(Duration::from_secs);
    }
    raw.parse::<u64>().ok().map(Duration::from_secs)
}
