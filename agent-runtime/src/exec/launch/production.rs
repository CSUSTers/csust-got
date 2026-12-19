use super::super::deferred::DeferredCommandCleanup;
use super::super::supervisor::CommandSupervisor;
use super::super::*;

pub(super) struct PreparedProductionCommand {
    pub(super) child: Child,
    pub(super) group: CommandCgroup,
    pub(super) cgroup_name: String,
    pub(super) cpu_budget: Duration,
    pub(super) startup_status: ExecStartupStatusReader,
    pub(super) lifecycle: CommandLifecycleLease,
}

struct PrepareCleanupGuard<'a> {
    supervisor: &'a CommandSupervisor,
    group: Option<CommandCgroup>,
    lifecycle: Option<CommandLifecycleLease>,
    cleanup_dir: Option<PathBuf>,
}

impl Drop for PrepareCleanupGuard<'_> {
    fn drop(&mut self) {
        if self.group.is_none() && self.lifecycle.is_none() && self.cleanup_dir.is_none() {
            return;
        }
        if let Some(lifecycle) = self.lifecycle.take() {
            lifecycle.request_revoke();
        }
        let group = self.group.take();
        let cleanup_dir = self.cleanup_dir.take();
        if group.is_some() || cleanup_dir.is_some() {
            self.supervisor
                .inner
                .deferred
                .retain(DeferredCommandCleanup::new_unlaunched(
                    group,
                    cleanup_dir,
                    None,
                ));
            self.supervisor.inner.health.latch_cleanup_failure();
        }
    }
}

#[allow(clippy::too_many_arguments)]
pub(super) async fn prepare<F>(
    supervisor: &CommandSupervisor,
    cgroups: &CgroupManager,
    exec_helper: &Path,
    rlimits: &RlimitSpec,
    identity: &CommandIdentity,
    target: ExecTarget,
    launch_factory: &mut Option<F>,
    timeout: Duration,
    cleanup_dir: Option<PathBuf>,
    #[cfg(feature = "c7-test-support")] spawn_controls: &SpawnControls,
) -> Result<PreparedProductionCommand, SupervisorError>
where
    F: FnOnce() -> Result<CommandLaunch, String>,
{
    let group = {
        let cgroups = cgroups.clone();
        let identity = identity.clone();
        tokio::task::spawn_blocking(move || cgroups.create(&identity))
            .await
            .map_err(|_| {
                supervisor.inner.health.latch_enforcement_failure();
                SupervisorError::Unavailable(supervisor.inner.health.reason())
            })?
            .map_err(|_| {
                supervisor.inner.health.latch_enforcement_failure();
                SupervisorError::Unavailable(supervisor.inner.health.reason())
            })?
    };
    let mut guard = PrepareCleanupGuard {
        supervisor,
        group: Some(group),
        lifecycle: None,
        cleanup_dir,
    };
    #[cfg(feature = "c7-test-support")]
    if spawn_controls.fixture_cpu_stat
        && tokio::fs::write(
            guard
                .group
                .as_ref()
                .expect("group set")
                .path()
                .join("cpu.stat"),
            "usage_usec 0\n",
        )
        .await
        .is_err()
    {
        supervisor.inner.health.latch_enforcement_failure();
        if let Some(group) = guard.group.take() {
            let _ = group.kill_wait_remove().await;
        }
        guard.cleanup_dir = None;
        return Err(SupervisorError::Unavailable(
            supervisor.inner.health.reason(),
        ));
    }
    let cgroup_name = guard.group.as_ref().expect("group set").name().to_string();
    let cpu_budget = cgroups.limits().cpu_budget.min(timeout);
    let launch = match launch_factory
        .take()
        .expect("launch factory is consumed once")()
    {
        Ok(launch) => launch,
        Err(error) => {
            let group = guard.group.take().expect("group set");
            guard.cleanup_dir = None;
            let cleanup_error = group.kill_wait_remove().await.err();
            if cleanup_error.is_some() {
                supervisor.inner.health.latch_cleanup_failure();
            }
            let message = match cleanup_error {
                Some(cleanup_error) => format!(
                    "prepare command environment failed: {error}; cgroup cleanup failed: {cleanup_error}"
                ),
                None => format!("prepare command environment failed: {error}"),
            };
            return Err(SupervisorError::Spawn(message));
        }
    };
    guard.lifecycle = Some(launch.lifecycle);
    if let Err(error) = validate_environment(&launch.environment) {
        return reject_launch_before_spawn(&mut guard, error.to_string()).await;
    }
    let spec = ExecSpec {
        cgroup_procs: guard
            .group
            .as_ref()
            .expect("group set")
            .procs_path()
            .to_path_buf(),
        program: target.program,
        args: target.args,
        cwd: target.cwd,
        env: launch.environment,
        rlimits: rlimits.clone(),
    };
    if let Err(error) = serialize_exec_spec(&spec) {
        return reject_launch_before_spawn(&mut guard, error.to_string()).await;
    }
    #[cfg(not(feature = "c7-test-support"))]
    let spawn_result =
        spawn_exec_helper_with_control_async(exec_helper, &spec, launch.control_source).await;
    #[cfg(feature = "c7-test-support")]
    let spawn_result = spawn_exec_helper_with_control_and_controls_async(
        exec_helper,
        &spec,
        launch.control_source,
        spawn_controls.clone(),
    )
    .await;
    match spawn_result {
        Ok(spawned) => {
            guard.cleanup_dir = None;
            Ok(PreparedProductionCommand {
                child: spawned.child,
                group: guard.group.take().expect("group set"),
                cgroup_name,
                cpu_budget,
                startup_status: spawned.status,
                lifecycle: guard.lifecycle.take().expect("lifecycle set"),
            })
        }
        Err(_) => {
            supervisor.inner.health.latch_enforcement_failure();
            let revoke_result = revoke_before_cgroup_cleanup(
                guard.lifecycle.as_ref().expect("lifecycle set"),
                &supervisor.inner.health,
            )
            .await;
            guard.lifecycle = None;
            match revoke_result {
                Ok(()) => {
                    let group = guard.group.take().expect("group set");
                    guard.cleanup_dir = None;
                    let cleanup_error = group.kill_wait_remove().await.err();
                    if cleanup_error.is_some() {
                        supervisor.inner.health.latch_cleanup_failure();
                    }
                    Err(SupervisorError::Unavailable(
                        supervisor.inner.health.reason(),
                    ))
                }
                Err(revoke_error) => {
                    let group = guard.group.take();
                    let cleanup_dir = guard.cleanup_dir.take();
                    supervisor
                        .inner
                        .deferred
                        .retain(DeferredCommandCleanup::new_unlaunched(
                            group,
                            cleanup_dir,
                            None,
                        ));
                    supervisor.inner.health.latch_cleanup_failure();
                    Err(SupervisorError::CleanupDeferred(format!(
                        "command binding cleanup failed: {revoke_error}"
                    )))
                }
            }
        }
    }
}

async fn reject_launch_before_spawn(
    guard: &mut PrepareCleanupGuard<'_>,
    reason: String,
) -> Result<PreparedProductionCommand, SupervisorError> {
    let supervisor = guard.supervisor;
    let revoke_result = revoke_before_cgroup_cleanup(
        guard.lifecycle.as_ref().expect("lifecycle set"),
        &supervisor.inner.health,
    )
    .await;
    guard.lifecycle = None;
    match revoke_result {
        Ok(()) => {
            let group = guard.group.take().expect("group set");
            guard.cleanup_dir = None;
            let cleanup_error = group.kill_wait_remove().await.err();
            if cleanup_error.is_some() {
                supervisor.inner.health.latch_cleanup_failure();
            }
            let mut failures = vec![reason];
            if let Some(cleanup_error) = cleanup_error {
                failures.push(format!("cgroup cleanup failed: {cleanup_error}"));
            }
            Err(SupervisorError::Spawn(failures.join("; ")))
        }
        Err(revoke_error) => {
            let group = guard.group.take();
            let cleanup_dir = guard.cleanup_dir.take();
            supervisor
                .inner
                .deferred
                .retain(DeferredCommandCleanup::new_unlaunched(
                    group,
                    cleanup_dir,
                    None,
                ));
            supervisor.inner.health.latch_cleanup_failure();
            Err(SupervisorError::CleanupDeferred(format!(
                "command binding cleanup failed: {revoke_error}"
            )))
        }
    }
}

pub(super) async fn revoke_before_cgroup_cleanup(
    lifecycle: &CommandLifecycleLease,
    health: &BashHealth,
) -> Result<(), String> {
    lifecycle
        .revoke_and_wait_with_slow_observer(|| {
            health.latch_cleanup_failure();
        })
        .await
        .map(|_| ())
        .map_err(|error| error.to_string())
}
