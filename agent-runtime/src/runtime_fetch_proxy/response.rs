use super::{
    CommandBindingPhase, LocalResponseState, OutputCommitGuard, RuntimeFetchProxyError,
    session::protocol_error,
    state_error,
    terminal::{LocalTerminalWriter, SessionTaskResult},
};
use crate::{
    exec::BashHealth,
    fetch_protocol::{
        BrokerFrame, ClientFrame, LocalClientFrame, LocalResponseEnd, LocalRuntimeFrame,
        read_broker_frame, read_local_client_frame, write_client_frame,
    },
    workspace_budget::WorkspaceBudget,
};
use bytes::Bytes;
use std::sync::{Arc, Mutex};
use tokio::net::unix::{OwnedReadHalf, OwnedWriteHalf};
use tokio_util::sync::CancellationToken;

struct AsyncOutputCommitGuard {
    guard: Option<OutputCommitGuard>,
}

impl AsyncOutputCommitGuard {
    async fn open(
        namespace_key: String,
        output_path: String,
        budget: WorkspaceBudget,
        phase: Arc<Mutex<CommandBindingPhase>>,
        health: BashHealth,
    ) -> Result<Self, RuntimeFetchProxyError> {
        let guard = tokio::task::spawn_blocking(move || {
            OutputCommitGuard::new_with_health_and_namespace_key(
                budget.root(),
                &namespace_key,
                &output_path,
                &budget,
                phase,
                health,
            )
        })
        .await
        .map_err(|_| RuntimeFetchProxyError::new("proxy output setup task failed"))??;
        Ok(Self { guard: Some(guard) })
    }

    async fn write_chunk(&mut self, bytes: Bytes) -> Result<(), RuntimeFetchProxyError> {
        let mut guard = self
            .guard
            .take()
            .ok_or_else(|| RuntimeFetchProxyError::new("output commit guard is unavailable"))?;
        let (guard, result) = tokio::task::spawn_blocking(move || {
            let result = guard.write_chunk(&bytes);
            (guard, result)
        })
        .await
        .map_err(|_| RuntimeFetchProxyError::new("proxy output write task failed"))?;
        self.guard = Some(guard);
        result
    }

    async fn commit_if_active(mut self) -> Result<(), RuntimeFetchProxyError> {
        let guard = self
            .guard
            .take()
            .ok_or_else(|| RuntimeFetchProxyError::new("output commit guard is unavailable"))?;
        tokio::task::spawn_blocking(move || guard.commit_if_active())
            .await
            .map_err(|_| RuntimeFetchProxyError::new("proxy output commit task failed"))??;
        Ok(())
    }

    async fn abort(mut self) {
        if let Some(guard) = self.guard.take() {
            let _ = tokio::task::spawn_blocking(move || drop(guard)).await;
        }
    }
}

impl Drop for AsyncOutputCommitGuard {
    fn drop(&mut self) {
        if let Some(guard) = self.guard.take() {
            if let Ok(handle) = tokio::runtime::Handle::try_current() {
                handle.spawn_blocking(move || drop(guard));
            } else {
                drop(guard);
            }
        }
    }
}

async fn abort_output(output: &mut Option<AsyncOutputCommitGuard>) {
    if let Some(guard) = output.take() {
        guard.abort().await;
    }
}

#[allow(clippy::too_many_arguments)]
pub(super) async fn relay_response(
    local_reader: &mut OwnedReadHalf,
    terminal: &mut LocalTerminalWriter<OwnedWriteHalf>,
    mut broker_reader: OwnedReadHalf,
    mut broker_writer: OwnedWriteHalf,
    output_path: Option<String>,
    check_status: bool,
    phase: Arc<Mutex<CommandBindingPhase>>,
    namespace_key: &str,
    budget: &WorkspaceBudget,
    context_health: BashHealth,
    cancel: CancellationToken,
) -> SessionTaskResult {
    let mut response_state = LocalResponseState::default();
    let mut output = match output_path {
        Some(path) => Some(
            AsyncOutputCommitGuard::open(
                namespace_key.to_string(),
                path,
                budget.clone(),
                Arc::clone(&phase),
                context_health,
            )
            .await?,
        ),
        None => None,
    };
    let mut response_status = None;
    let mut response_bytes = 0_u64;
    loop {
        let frame = tokio::select! {
            biased;
            _ = cancel.cancelled() => {
                let _ = write_client_frame(&mut broker_writer, &ClientFrame::Cancel).await;
                abort_output(&mut output).await;
                return Err(RuntimeFetchProxyError::network("local session was revoked"));
            }
            local_frame = read_local_client_frame(local_reader) => {
                let _ = write_client_frame(&mut broker_writer, &ClientFrame::Cancel).await;
                abort_output(&mut output).await;
                return match local_frame {
                    Ok(LocalClientFrame::Cancel) => {
                        Err(RuntimeFetchProxyError::network("local session was canceled"))
                    }
                    _ => Err(state_error("local request frame follows BodyEnd")),
                };
            }
            frame = read_broker_frame(&mut broker_reader) => match frame {
                Ok(frame) => frame,
                Err(error) => {
                    abort_output(&mut output).await;
                    return Err(protocol_error(error));
                }
            },
        };
        match frame {
            BrokerFrame::ResponseHead(head) => {
                if let Err(error) = response_state.response_head() {
                    abort_output(&mut output).await;
                    return Err(error);
                }
                response_status = Some(head.status);
                if let Err(error) = terminal
                    .send_nonterminal(&LocalRuntimeFrame::ResponseHead(head))
                    .await
                {
                    abort_output(&mut output).await;
                    return Err(error);
                }
            }
            BrokerFrame::ResponseChunk(bytes) => {
                if let Err(error) = response_state.response_chunk(bytes.len()) {
                    abort_output(&mut output).await;
                    return Err(error);
                }
                response_bytes = match response_bytes.checked_add(bytes.len() as u64) {
                    Some(total) => total,
                    None => {
                        abort_output(&mut output).await;
                        return Err(RuntimeFetchProxyError::new(
                            "broker response length overflow",
                        ));
                    }
                };
                if let Some(guard) = output.as_mut() {
                    if let Err(error) = guard.write_chunk(bytes).await {
                        abort_output(&mut output).await;
                        return Err(error);
                    }
                } else if let Err(error) = terminal
                    .send_nonterminal(&LocalRuntimeFrame::ResponseChunk(bytes))
                    .await
                {
                    abort_output(&mut output).await;
                    return Err(error);
                }
            }
            BrokerFrame::ResponseEnd(end) => {
                if end.body_bytes != response_bytes {
                    abort_output(&mut output).await;
                    return Err(state_error(
                        "broker response length does not match streamed body",
                    ));
                }
                let should_commit =
                    !check_status || response_status.is_some_and(|status| status < 400);
                let output_committed = if should_commit && let Some(guard) = output.take() {
                    guard.commit_if_active().await?;
                    true
                } else {
                    abort_output(&mut output).await;
                    false
                };
                response_state.response_end()?;
                return Ok(terminal
                    .send_terminal(&LocalRuntimeFrame::ResponseEnd(LocalResponseEnd {
                        protocol_version: end.protocol_version,
                        body_bytes: end.body_bytes,
                        output_committed,
                    }))
                    .await);
            }
            BrokerFrame::Error(error) => {
                abort_output(&mut output).await;
                response_state.error()?;
                return Ok(terminal
                    .send_terminal(&LocalRuntimeFrame::Error(error))
                    .await);
            }
            _ => {
                abort_output(&mut output).await;
                return Err(state_error("broker response frame is out of order"));
            }
        }
    }
}
