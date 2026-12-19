use crate::{
    AppState, BashRequest, BashResponse, CommonRequest, EditRequest, GrepRequest, ReadBytesRequest,
    ReadRequest, ResetRequest, ResetResponse, RuntimeError, StatusResponse, TextResponse,
    WriteBytesResponse, WriteRequest,
    bash::run_bash,
    fetch_auth::constant_time_eq,
    identity::RuntimeIdentity,
    namespace_gate::NamespaceGateError,
    runtime_env,
    workspace_fs::{
        WRITE_BYTES_DEFAULT_MAX_BYTES, WRITE_BYTES_HARD_MAX_BYTES, edit_file, grep_files,
        open_workspace_file_stream, read_file, reset_namespace, write_file,
        write_workspace_bytes_stream,
    },
};
use axum::{
    Json, Router,
    body::Body,
    extract::{OriginalUri, State},
    http::{HeaderMap, header},
    response::{IntoResponse, Response},
    routing::{get, post},
};
use serde::Serialize;
use std::{
    sync::Arc,
    time::{Instant, SystemTime, UNIX_EPOCH},
};
use tracing::{info, warn};

const HEADER_NAMESPACE: &str = "x-runtime-namespace";
const HEADER_RUN_ID: &str = "x-runtime-run-id";
const HEADER_CWD: &str = "x-runtime-cwd";
const HEADER_PATH: &str = "x-runtime-path";
const HEADER_MAX_BYTES: &str = "x-runtime-max-bytes";

#[derive(Debug, Serialize)]
struct TraceRecord {
    run_id_hash: String,
    namespace_hash: String,
    op: String,
    duration_ms: u128,
    ok: bool,
    error: String,
    exit_code: Option<i32>,
    truncated: bool,
    timestamp_ms: u128,
}

pub(crate) fn app(state: AppState) -> Router {
    let state = Arc::new(state);
    Router::new()
        .route("/v1/read", post(read_handler))
        .route("/v1/read_bytes", post(read_bytes_handler))
        .route("/v1/write_bytes", post(write_bytes_handler))
        .route("/v1/grep", post(grep_handler))
        .route("/v1/write", post(write_handler))
        .route("/v1/edit", post(edit_handler))
        .route("/v1/bash", post(bash_handler))
        .route("/v1/reset", post(reset_handler))
        .route("/v1/status", get(status_handler))
        .route("/v1/skills", get(skills_handler))
        .with_state(state)
}

async fn read_bytes_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
    Json(req): Json<ReadBytesRequest>,
) -> Result<Response, RuntimeError> {
    authorize(&state, &headers)?;
    let identity = RuntimeIdentity::from_common(&req.common)?;
    let use_lease = state
        .namespace_gate
        .acquire_use(identity.namespace_key())
        .await
        .map_err(namespace_gate_runtime_error)?;
    let start = Instant::now();
    let result = open_workspace_file_stream(&state, &req, &identity, use_lease).await;
    write_trace(
        &state,
        &req.common,
        "read_bytes",
        start,
        result.as_ref().err(),
        None,
        false,
    )
    .await;
    result
}

async fn write_bytes_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
    body: Body,
) -> Result<Json<WriteBytesResponse>, RuntimeError> {
    authorize(&state, &headers)?;
    let common = CommonRequest {
        namespace: required_header(&headers, HEADER_NAMESPACE)?,
        run_id: required_header(&headers, HEADER_RUN_ID)?,
        cwd: optional_header(&headers, HEADER_CWD)?.unwrap_or_else(crate::default_cwd),
    };
    let path = required_header(&headers, HEADER_PATH)?;
    let max_bytes = parse_max_bytes_header(&headers)?;
    if let Some(declared_len) = headers
        .get(header::CONTENT_LENGTH)
        .and_then(|value| value.to_str().ok())
        .and_then(|raw| raw.trim().parse::<u64>().ok())
        && declared_len > max_bytes
    {
        return Err(RuntimeError::payload_too_large(format!(
            "write_bytes failed: content-length {declared_len} exceeds max_bytes {max_bytes}"
        )));
    }
    let identity = RuntimeIdentity::from_common(&common)?;
    let use_lease = Arc::new(
        state
            .namespace_gate
            .acquire_use(identity.namespace_key())
            .await
            .map_err(namespace_gate_runtime_error)?,
    );
    let start = Instant::now();
    let result = write_workspace_bytes_stream(
        &state, &common, &path, max_bytes, &identity, use_lease, body,
    )
    .await;
    write_trace(
        &state,
        &common,
        "write_bytes",
        start,
        result.as_ref().err(),
        None,
        false,
    )
    .await;
    result.map(Json)
}

fn required_header(headers: &HeaderMap, name: &'static str) -> Result<String, RuntimeError> {
    let value = headers
        .get(name)
        .ok_or_else(|| RuntimeError::bad_request(format!("missing required header {name}")))?
        .to_str()
        .map_err(|_| RuntimeError::bad_request(format!("header {name} must be valid UTF-8")))?;
    if value.trim().is_empty() {
        return Err(RuntimeError::bad_request(format!("header {name} is empty")));
    }
    Ok(value.to_string())
}

fn optional_header(
    headers: &HeaderMap,
    name: &'static str,
) -> Result<Option<String>, RuntimeError> {
    let Some(value) = headers.get(name) else {
        return Ok(None);
    };
    let text = value
        .to_str()
        .map_err(|_| RuntimeError::bad_request(format!("header {name} must be valid UTF-8")))?;
    if text.trim().is_empty() {
        Ok(None)
    } else {
        Ok(Some(text.to_string()))
    }
}

fn parse_max_bytes_header(headers: &HeaderMap) -> Result<u64, RuntimeError> {
    let Some(raw) = optional_header(headers, HEADER_MAX_BYTES)? else {
        return Ok(WRITE_BYTES_DEFAULT_MAX_BYTES);
    };
    let parsed = raw
        .trim()
        .parse::<u64>()
        .map_err(|_| RuntimeError::bad_request("x-runtime-max-bytes must be a positive integer"))?;
    if parsed == 0 {
        return Err(RuntimeError::bad_request("max_bytes must be positive"));
    }
    Ok(parsed.min(WRITE_BYTES_HARD_MAX_BYTES))
}

async fn read_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
    Json(req): Json<ReadRequest>,
) -> Result<Json<TextResponse>, RuntimeError> {
    authorize(&state, &headers)?;
    let identity = RuntimeIdentity::from_common(&req.common)?;
    let use_lease = state
        .namespace_gate
        .acquire_use(identity.namespace_key())
        .await
        .map_err(namespace_gate_runtime_error)?;
    #[cfg(test)]
    state
        .namespace_use_test_hooks
        .pause(
            crate::namespace_gate::Operation::Read,
            crate::namespace_gate::Phase::LeaseAcquired,
        )
        .await;
    let start = Instant::now();
    let result = read_file(&state, &req, &identity, use_lease).await;
    let truncated = result
        .as_ref()
        .map(|response| response.truncated)
        .unwrap_or(false);
    write_trace(
        &state,
        &req.common,
        "read",
        start,
        result.as_ref().err(),
        None,
        truncated,
    )
    .await;
    result.map(Json)
}

async fn grep_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
    Json(req): Json<GrepRequest>,
) -> Result<Json<TextResponse>, RuntimeError> {
    authorize(&state, &headers)?;
    let identity = RuntimeIdentity::from_common(&req.common)?;
    let use_lease = state
        .namespace_gate
        .acquire_use(identity.namespace_key())
        .await
        .map_err(namespace_gate_runtime_error)?;
    #[cfg(test)]
    state
        .namespace_use_test_hooks
        .pause(
            crate::namespace_gate::Operation::Grep,
            crate::namespace_gate::Phase::LeaseAcquired,
        )
        .await;
    let start = Instant::now();
    let result = grep_files(&state, &req, &identity, use_lease).await;
    let truncated = result.as_ref().map(|r| r.truncated).unwrap_or(false);
    write_trace(
        &state,
        &req.common,
        "grep",
        start,
        result.as_ref().err(),
        None,
        truncated,
    )
    .await;
    result.map(Json)
}

async fn write_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
    Json(req): Json<WriteRequest>,
) -> Result<Json<TextResponse>, RuntimeError> {
    authorize(&state, &headers)?;
    let common = req.common.clone();
    let identity = RuntimeIdentity::from_common(&common)?;
    let use_lease = Arc::new(
        state
            .namespace_gate
            .acquire_use(identity.namespace_key())
            .await
            .map_err(namespace_gate_runtime_error)?,
    );
    #[cfg(test)]
    state
        .namespace_use_test_hooks
        .pause(
            crate::namespace_gate::Operation::Write,
            crate::namespace_gate::Phase::LeaseAcquired,
        )
        .await;
    let start = Instant::now();
    let result = write_file(&state, req, &identity, use_lease).await;
    write_trace(
        &state,
        &common,
        "write",
        start,
        result.as_ref().err(),
        None,
        false,
    )
    .await;
    result.map(Json)
}

async fn edit_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
    Json(req): Json<EditRequest>,
) -> Result<Json<TextResponse>, RuntimeError> {
    authorize(&state, &headers)?;
    let common = req.common.clone();
    let identity = RuntimeIdentity::from_common(&common)?;
    let use_lease = Arc::new(
        state
            .namespace_gate
            .acquire_use(identity.namespace_key())
            .await
            .map_err(namespace_gate_runtime_error)?,
    );
    #[cfg(test)]
    state
        .namespace_use_test_hooks
        .pause(
            crate::namespace_gate::Operation::Edit,
            crate::namespace_gate::Phase::LeaseAcquired,
        )
        .await;
    let start = Instant::now();
    let result = edit_file(&state, req, &identity, use_lease).await;
    write_trace(
        &state,
        &common,
        "edit",
        start,
        result.as_ref().err(),
        None,
        false,
    )
    .await;
    result.map(Json)
}

async fn bash_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
    request: Result<Json<BashRequest>, axum::extract::rejection::JsonRejection>,
) -> Result<Json<BashResponse>, RuntimeError> {
    authorize(&state, &headers)?;
    let Json(req) = request.map_err(|_| RuntimeError::bad_request("runtime_env_request"))?;
    let identity = RuntimeIdentity::from_common(&req.common)?;
    let use_lease = state
        .namespace_gate
        .acquire_use(identity.namespace_key())
        .await
        .map_err(namespace_gate_runtime_error)?;
    #[cfg(test)]
    state
        .namespace_use_test_hooks
        .pause(
            crate::namespace_gate::Operation::Bash,
            crate::namespace_gate::Phase::LeaseAcquired,
        )
        .await;
    let start = Instant::now();
    let result = run_bash(&state, &req, &identity, use_lease).await;
    let exit_code = result.as_ref().ok().map(|r| r.exit_code);
    let truncated = result.as_ref().map(|r| r.truncated).unwrap_or(false);
    write_trace(
        &state,
        &req.common,
        "bash",
        start,
        result.as_ref().err(),
        exit_code,
        truncated,
    )
    .await;
    result.map(Json)
}

async fn status_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
) -> Result<Json<StatusResponse>, RuntimeError> {
    authorize(&state, &headers)?;
    let bash_ready = state.command_supervisor.is_some() && state.bash_health.is_ready();
    let fetch_enabled = state.fetch_proxy.is_enabled();
    let fetch_ready = state.fetch_proxy.probe().await;
    let supervisor_dumpable = crate::sandbox::runtime_supervisor_dumpable().unwrap_or(true);
    let mut readiness_errors = Vec::new();
    if !bash_ready {
        readiness_errors.push(if !state.bash_health.is_ready() {
            state.bash_health.reason()
        } else if state.bash_readiness_error.is_empty() {
            "bash unavailable".to_string()
        } else {
            state.bash_readiness_error.clone()
        });
    }
    if fetch_enabled && state.require_fetch_for_readiness && !fetch_ready {
        readiness_errors.push("fetch broker unavailable".to_string());
    }
    if supervisor_dumpable {
        readiness_errors.push("runtime supervisor is dumpable".to_string());
    }
    Ok(Json(StatusResponse {
        runtime_env: true,
        bash_env_version: runtime_env::BASH_ENV_VERSION,
        ok: bash_ready
            && !supervisor_dumpable
            && (!fetch_enabled || !state.require_fetch_for_readiness || fetch_ready),
        version: env!("CARGO_PKG_VERSION").to_string(),
        workspace_root: state.workspace_root.display().to_string(),
        skills_root: state
            .skills_root
            .as_ref()
            .map(|root| root.display().to_string())
            .unwrap_or_default(),
        bash_sandbox: state.bash_sandbox.as_str().to_string(),
        bash_ready,
        fetch_enabled,
        fetch_ready,
        supervisor_dumpable,
        policy_version: state.fetch_proxy.policy_version().to_string(),
        readiness_error: readiness_errors.join("; "),
    }))
}

async fn skills_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
    OriginalUri(uri): OriginalUri,
) -> Result<Response, RuntimeError> {
    authorize(&state, &headers)?;
    if uri.query().is_some_and(|query| !query.is_empty()) {
        return Err(RuntimeError::bad_request(
            "skills snapshot does not accept query parameters",
        ));
    }
    Ok((
        [(header::CONTENT_TYPE, "application/json")],
        state.skill_snapshot.json_bytes(),
    )
        .into_response())
}

async fn reset_handler(
    State(state): State<Arc<AppState>>,
    headers: HeaderMap,
    Json(req): Json<ResetRequest>,
) -> Result<Json<ResetResponse>, RuntimeError> {
    authorize(&state, &headers)?;
    let identity = RuntimeIdentity::from_common(&req.common)?;
    let _reset_lease = state
        .namespace_gate
        .try_acquire_reset(identity.namespace_key())
        .map_err(namespace_gate_runtime_error)?
        .ok_or_else(|| RuntimeError::conflict("namespace is active"))?;
    let start = Instant::now();
    let result = reset_namespace(&state, &req, &identity).await;
    write_trace(
        &state,
        &req.common,
        "reset",
        start,
        result.as_ref().err(),
        None,
        false,
    )
    .await;
    result.map(Json)
}

fn namespace_gate_runtime_error(error: NamespaceGateError) -> RuntimeError {
    RuntimeError::internal(format!("namespace gate failed: {error}"))
}

fn authorize(state: &AppState, headers: &HeaderMap) -> Result<(), RuntimeError> {
    let Some(expected) = &state.auth_token else {
        return Ok(());
    };
    let supplied = headers
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.strip_prefix("Bearer "));
    if supplied.is_some_and(|token| {
        constant_time_eq(expected.expose_secret().as_bytes(), token.as_bytes())
    }) {
        Ok(())
    } else {
        Err(RuntimeError::forbidden("unauthorized"))
    }
}

async fn write_trace(
    state: &AppState,
    common: &CommonRequest,
    op: &str,
    start: Instant,
    err: Option<&RuntimeError>,
    exit_code: Option<i32>,
    truncated: bool,
) {
    let record = TraceRecord {
        run_id_hash: crate::hash(&common.run_id),
        namespace_hash: crate::hash(&common.namespace),
        op: op.to_string(),
        duration_ms: start.elapsed().as_millis(),
        ok: err.is_none(),
        error: err.map(|e| e.message.clone()).unwrap_or_default(),
        exit_code,
        truncated,
        timestamp_ms: SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_millis(),
    };
    if err.is_some() {
        warn!(run_id_hash = %record.run_id_hash, op = %record.op, error = %record.error, "runtime operation failed");
    } else {
        info!(run_id_hash = %record.run_id_hash, op = %record.op, duration_ms = record.duration_ms, "runtime operation completed");
    }
    let Ok(mut line) = serde_json::to_vec(&record) else {
        return;
    };
    line.push(b'\n');
    let _ = state.trace_sink.append_record(line).await;
}
