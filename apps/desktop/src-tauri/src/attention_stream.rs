use crate::attention_contract::kent::api::{
    connection as cn, server::ServerNotReadyReason, shared as pb, workflow_task as at,
};
use buffa::{extension::ExtensionSet, Message, MessageName};
use buffa_descriptor::{
    DescriptorPool, FieldKind, MethodDescriptor, ReflectMessage, Reflectable, SingularKind,
    ValueRef,
};
use futures_util::{SinkExt, StreamExt};
use heck::ToSnakeCase;
use std::{fmt, io::ErrorKind, sync::LazyLock, time::Duration};
use tokio::net::TcpStream;
use tokio_tungstenite::{
    tungstenite::{
        error::ProtocolError,
        http::StatusCode,
        protocol::{frame::coding::CloseCode, CloseFrame},
        Error as SocketError, Message as Frame,
    },
    MaybeTlsStream, WebSocketStream,
};

type Socket = WebSocketStream<MaybeTlsStream<TcpStream>>;
const PROTOCOL: &str = env!("KENT_PROTOCOL_VERSION");
const SETUP_TIMEOUT: Duration = Duration::from_secs(30);

#[derive(Debug)]
pub enum End {
    Socket(SocketError),
    Closed(Option<CloseFrame>),
    SetupTimeout,
    Rejected(Rejection),
    Handshake(Box<cn::HandshakeError>),
    IdentityMismatch,
    Start(Box<at::AttentionNotificationStartError>),
    Complete(pb::StreamCompletion),
}

#[derive(Clone, serde::Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub(super) enum FailureReport {
    Completion {
        code: i32,
        message: String,
        #[serde(rename = "transcriptCloseReason")]
        transcript_close_reason: Option<i32>,
    },
    Start,
    OnboardingRequired,
    ActivationFailed,
    Handshake,
    Transport,
    Closed,
    SetupTimeout,
    IdentityMismatch,
    Socket,
    InvalidFrame,
}

impl End {
    pub(super) fn failure(self) -> FailureReport {
        match self {
            Self::Complete(completion) => {
                let (Some(code), Some(message)) = (completion.code, completion.message) else {
                    unreachable!("Successful completions are handled before failure reporting");
                };
                FailureReport::Completion {
                    code: code.to_i32(),
                    message,
                    transcript_close_reason: completion
                        .transcript_close_reason
                        .map(|reason| reason.to_i32()),
                }
            }
            Self::Start(error) => {
                use at::attention_notification_start_error::Detail;
                match (error.code.as_str(), error.detail) {
                    ("server_not_ready", Some(Detail::ServerNotReady(detail))) => {
                        match detail.reason.as_known() {
                            Some(ServerNotReadyReason::OnboardingRequired) => {
                                FailureReport::OnboardingRequired
                            }
                            Some(ServerNotReadyReason::ActivationFailed) => {
                                FailureReport::ActivationFailed
                            }
                            _ => FailureReport::Start,
                        }
                    }
                    _ => FailureReport::Start,
                }
            }
            Self::Handshake(_) => FailureReport::Handshake,
            Self::Rejected(Rejection::Failure(_)) => FailureReport::Transport,
            Self::Closed(_) => FailureReport::Closed,
            Self::SetupTimeout => FailureReport::SetupTimeout,
            Self::IdentityMismatch => FailureReport::IdentityMismatch,
            Self::Socket(_) => FailureReport::Socket,
            Self::Rejected(_) => FailureReport::InvalidFrame,
        }
    }

    pub fn transient(&self) -> bool {
        match self {
            Self::Complete(completion) => {
                completion.code.and_then(|code| code.as_known())
                    == Some(pb::StreamFailureCode::StreamGap)
            }
            Self::SetupTimeout
            | Self::Closed(
                None
                | Some(CloseFrame {
                    code:
                        CloseCode::Normal | CloseCode::Away | CloseCode::Restart | CloseCode::Again,
                    ..
                }),
            )
            | Self::Socket(
                SocketError::ConnectionClosed
                | SocketError::Protocol(ProtocolError::ResetWithoutClosingHandshake),
            ) => true,
            Self::Socket(SocketError::Io(error)) => matches!(
                error.kind(),
                ErrorKind::ConnectionRefused
                    | ErrorKind::ConnectionReset
                    | ErrorKind::ConnectionAborted
                    | ErrorKind::BrokenPipe
                    | ErrorKind::TimedOut
                    | ErrorKind::UnexpectedEof
                    | ErrorKind::NetworkUnreachable
                    | ErrorKind::HostUnreachable
                    | ErrorKind::NetworkDown
            ),
            Self::Socket(SocketError::Http(response)) => matches!(
                response.status(),
                StatusCode::BAD_GATEWAY
                    | StatusCode::SERVICE_UNAVAILABLE
                    | StatusCode::GATEWAY_TIMEOUT
            ),
            _ => false,
        }
    }

    pub fn completed(&self) -> bool {
        matches!(self, Self::Complete(completion) if completion.code.is_none())
    }
}

impl fmt::Display for End {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Socket(SocketError::Io(error)) => {
                write!(out, "Attention socket I/O: {:?}", error.kind())
            }
            Self::Socket(SocketError::Http(response)) => {
                write!(out, "Attention socket HTTP status: {}", response.status())
            }
            Self::Socket(_) => out.write_str("Attention socket failed"),
            Self::Closed(None) => out.write_str("Attention socket closed"),
            Self::Closed(Some(frame)) => {
                write!(out, "Attention socket closed: {}", u16::from(frame.code))
            }
            Self::SetupTimeout => out.write_str("Attention subscription setup timed out"),
            Self::Rejected(error) => write!(out, "Attention subscription setup rejected: {error}"),
            Self::Handshake(error) => {
                use cn::handshake_error::Detail;
                let kind = match &error.detail {
                    Some(Detail::ProtocolVersionMismatch(_)) => "protocol_version_mismatch",
                    Some(Detail::InternalFailure(_)) => "internal_failure",
                    None => "unknown",
                };
                write!(out, "Attention handshake rejected: {kind}")
            }
            Self::IdentityMismatch => out.write_str(
                "Attention handshake reported an invalid server identity or protocol version",
            ),
            Self::Start(error) => {
                use at::attention_notification_start_error::Detail;
                let kind = match &error.detail {
                    Some(Detail::ServerNotReady(_)) => "server_not_ready",
                    Some(Detail::AuthRequired(_)) => "auth_required",
                    Some(Detail::InternalFailure(_)) => "internal_failure",
                    None => "unknown",
                };
                write!(out, "Attention subscription start rejected: {kind}")
            }
            Self::Complete(completion) => write!(
                out,
                "Attention subscription completed: {:?} {:?}",
                completion.code, completion.transcript_close_reason
            ),
        }
    }
}

impl From<SocketError> for End {
    fn from(value: SocketError) -> Self {
        Self::Socket(value)
    }
}

#[derive(Debug)]
pub enum Rejection {
    Malformed,
    Invalid(&'static str),
    UnexpectedOperation,
    WrongDirection,
    Failure(pb::TransportFailure),
}

impl fmt::Display for Rejection {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Malformed => out.write_str("Malformed attention Protobuf"),
            Self::Invalid(reason) => out.write_str(reason),
            Self::UnexpectedOperation => out.write_str("Unexpected attention operation"),
            Self::WrongDirection => out.write_str("Unexpected envelope direction or correlation"),
            Self::Failure(failure) => write!(out, "Attention transport failure {:?}", failure.code),
        }
    }
}

impl From<Rejection> for End {
    fn from(value: Rejection) -> Self {
        Self::Rejected(value)
    }
}

struct Operations {
    handshake: String,
    subscribe: String,
    event: String,
    complete: String,
}

static OPERATIONS: LazyLock<Operations> = LazyLock::new(|| {
    let pool = crate::attention_contract::__buffa_fds::descriptor_pool();
    let handshake = ("kent.api.connection", "ConnectionService", "Handshake");
    let subscribe = (
        "kent.api.workflow_task",
        "AttentionNotificationService",
        "Subscribe",
    );
    let operation = |(package, service, method): (&str, &str, &str)| {
        format!(
            "{}.{}.{}",
            package,
            service.to_snake_case(),
            method.to_snake_case()
        )
    };
    let handshake_method = method_options(method(pool, handshake));
    let subscribe_method = method_options(method(pool, subscribe));
    assert_eq!(
        handshake_method.kind.as_known(),
        Some(pb::OperationKind::Unary)
    );
    assert_eq!(
        subscribe_method.kind.as_known(),
        Some(pb::OperationKind::Subscription)
    );
    let associated = |association: &pb::OperationAssociation, input: &str| {
        let id = (
            association.package.as_str(),
            association.service.as_str(),
            association.method.as_str(),
        );
        assert_eq!(
            method_options(method(pool, id)).direction.as_known(),
            Some(pb::Direction::ServerToClient)
        );
        assert_eq!(pool.message(method(pool, id).input()).full_name(), input);
        operation(id)
    };
    Operations {
        handshake: operation(handshake),
        subscribe: operation(subscribe),
        event: associated(
            subscribe_method.event.as_option().unwrap(),
            at::AttentionNotificationEvent::FULL_NAME,
        ),
        complete: associated(
            subscribe_method.completion.as_option().unwrap(),
            pb::StreamCompletion::FULL_NAME,
        ),
    }
});

fn method<'a>(
    pool: &'a DescriptorPool,
    (package, service, method): (&str, &str, &str),
) -> &'a MethodDescriptor {
    pool.service_by_name(&format!("{package}.{service}"))
        .and_then(|service| service.method(method))
        .expect("Attention operation descriptor")
}

fn method_options(method: &MethodDescriptor) -> pb::KentMethodOptions {
    method
        .options()
        .and_then(|options| options.extension(&pb::KENT_METHOD))
        .expect("Attention operation metadata")
}

pub async fn observe<HandleEvent: std::future::Future<Output = ()>>(
    endpoint: &str,
    established: impl FnOnce(),
    mut event: impl FnMut(at::AttentionNotificationEvent) -> HandleEvent,
    mut reject: impl FnMut(Rejection),
) -> End {
    let mut socket = match tokio::time::timeout(SETUP_TIMEOUT, establish(endpoint)).await {
        Ok(Ok(socket)) => socket,
        Ok(Err(error)) => return error,
        Err(_) => return End::SetupTimeout,
    };
    established();
    loop {
        match receive(&mut socket).await {
            Ok(Ok(envelope)) => match notification(envelope) {
                Ok(Notification::Event(value)) => event(value).await,
                Ok(Notification::Complete(value)) => return End::Complete(value),
                Err(reason) => reject(reason),
            },
            Ok(Err(reason)) => reject(reason),
            Err(end) => return end,
        }
    }
}

async fn establish(endpoint: &str) -> Result<Socket, End> {
    use at::attention_notification_start_result::Outcome as Start;
    use cn::handshake_result::Outcome as Handshake;
    let (mut socket, _) = tokio_tungstenite::connect_async(endpoint).await?;
    let handshake: cn::HandshakeResult = request(
        &mut socket,
        &OPERATIONS.handshake,
        "handshake",
        cn::HandshakeRequest {
            protocol_version: PROTOCOL.into(),
            ..Default::default()
        },
    )
    .await?;
    match handshake.outcome {
        Some(Handshake::Success(success))
            if success
                .identity
                .as_option()
                .is_some_and(|identity| identity.protocol_version == PROTOCOL) => {}
        Some(Handshake::Success(_)) => return Err(End::IdentityMismatch),
        Some(Handshake::Error(failure)) => return Err(End::Handshake(failure)),
        None => return Err(Rejection::Invalid("missing handshake outcome").into()),
    }
    let start: at::AttentionNotificationStartResult = request(
        &mut socket,
        &OPERATIONS.subscribe,
        "subscribe",
        at::AttentionNotificationSubscribeRequest {
            include_inbox_task_count: cfg!(target_os = "macos"),
            ..Default::default()
        },
    )
    .await?;
    match start.outcome {
        Some(Start::Success(_)) => Ok(socket),
        Some(Start::Error(failure)) => Err(End::Start(failure)),
        None => Err(Rejection::Invalid("missing subscription start outcome").into()),
    }
}

async fn request<Response: Message + Reflectable>(
    socket: &mut Socket,
    operation: &str,
    correlation: &str,
    payload: impl Message,
) -> Result<Response, End> {
    use pb::envelope::Frame as Wire;
    let envelope = pb::Envelope {
        frame: Some(Wire::Call(Box::new(pb::Call {
            operation: operation.into(),
            correlation: Some(correlation.into()),
            payload: Some(payload.encode_to_vec()),
            ..Default::default()
        }))),
        ..Default::default()
    };
    socket
        .send(Frame::Binary(envelope.encode_to_vec().into()))
        .await?;
    match receive(socket).await??.frame {
        Some(Wire::Result(result)) if result.correlation.as_deref() == Some(correlation) => {
            if result.operation != operation {
                return Err(Rejection::UnexpectedOperation.into());
            }
            Ok(decode(result.payload.as_deref())?)
        }
        Some(Wire::TransportFailure(failure))
            if failure.correlation.as_deref() == Some(correlation) =>
        {
            if failure.code.as_known().is_none()
                || failure.code.as_known() == Some(pb::TransportFailureCode::Unspecified)
            {
                return Err(Rejection::Invalid("invalid transport failure code").into());
            }
            Err(Rejection::Failure(*failure).into())
        }
        Some(Wire::Result(_) | Wire::TransportFailure(_)) => {
            Err(Rejection::Invalid("unexpected response correlation").into())
        }
        _ => Err(Rejection::WrongDirection.into()),
    }
}

async fn receive(socket: &mut Socket) -> Result<Result<pb::Envelope, Rejection>, End> {
    loop {
        match socket.next().await.transpose()? {
            Some(Frame::Binary(bytes)) => {
                return Ok(pb::Envelope::decode_from_slice(&bytes)
                    .map_err(|_| Rejection::Malformed)
                    .and_then(|value| {
                        value
                            .frame
                            .as_ref()
                            .ok_or(Rejection::Invalid("missing envelope frame"))?;
                        Ok(value)
                    }))
            }
            Some(Frame::Ping(_)) => socket.flush().await?,
            Some(Frame::Pong(_)) => {}
            Some(Frame::Close(close)) => return Err(End::Closed(close)),
            None => return Err(End::Closed(None)),
            Some(_) => return Ok(Err(Rejection::Invalid("expected binary frame"))),
        }
    }
}

enum Notification {
    Event(at::AttentionNotificationEvent),
    Complete(pb::StreamCompletion),
}

fn notification(envelope: pb::Envelope) -> Result<Notification, Rejection> {
    let Some(pb::envelope::Frame::NotificationEvent(frame)) = envelope.frame else {
        return Err(Rejection::WrongDirection);
    };
    if frame.operation == OPERATIONS.event {
        decode(frame.payload.as_deref()).map(Notification::Event)
    } else if frame.operation == OPERATIONS.complete {
        let complete: pb::StreamCompletion = decode(frame.payload.as_deref())?;
        match (
            &complete.code,
            &complete.message,
            &complete.transcript_close_reason,
        ) {
            (None, None, None) => {}
            (Some(code), Some(_), _)
                if code.as_known() != Some(pb::StreamFailureCode::Unspecified) => {}
            _ => return Err(Rejection::Invalid("invalid attention completion")),
        }
        Ok(Notification::Complete(complete))
    } else {
        Err(Rejection::UnexpectedOperation)
    }
}

fn decode<M: Message + Reflectable>(payload: Option<&[u8]>) -> Result<M, Rejection> {
    let value = M::decode_from_slice(payload.ok_or(Rejection::Invalid("missing payload"))?)
        .map_err(|_| Rejection::Malformed)?;
    check_message(&*value.reflect())?;
    Ok(value)
}

fn check_message(value: &dyn ReflectMessage) -> Result<(), Rejection> {
    let mut result = Ok(());
    value.for_each_set(&mut |field, member| {
        if result.is_ok() {
            let kind = match field.kind() {
                FieldKind::Singular(kind)
                | FieldKind::List(kind)
                | FieldKind::Map { value: kind, .. } => kind,
            };
            result = check_value(value.pool(), kind, member);
        }
    });
    result?;
    let options = |field: &buffa_descriptor::FieldDescriptor| {
        field
            .options()
            .and_then(|options| options.extension(&pb::KENT_RESULT_FIELD))
    };
    let fields = value.message_descriptor().fields();
    if let Some(code) = fields.iter().find(|field| {
        options(field)
            .is_some_and(|option| option.role.as_known() == Some(pb::ResultFieldRole::ErrorCode))
    }) {
        let ValueRef::String(code) = value.get(code) else {
            unreachable!("Kent error code is a string");
        };
        if code.is_empty() {
            return Err(Rejection::Invalid("missing error code"));
        }
        if fields.iter().any(|field| {
            options(field).is_some_and(|option| {
                option.role.as_known() == Some(pb::ResultFieldRole::ErrorDetail)
                    && option.error_code.as_deref() == Some(code)
            }) && !value.has(field)
        }) {
            return Err(Rejection::Invalid("incorrect detail for known error code"));
        }
    }
    Ok(())
}

fn check_value(
    pool: &DescriptorPool,
    kind: SingularKind,
    value: ValueRef<'_>,
) -> Result<(), Rejection> {
    match (kind, value) {
        (SingularKind::Enum(index), ValueRef::EnumNumber(number))
            if pool.enumeration(index).value(number).is_none() =>
        {
            Err(Rejection::Invalid("unknown enum value"))
        }
        (_, ValueRef::Message(message)) => check_message(&*message),
        (_, ValueRef::List(list)) => {
            let mut result = Ok(());
            list.for_each(&mut |value| {
                if result.is_ok() {
                    result = check_value(pool, kind, value);
                }
            });
            result
        }
        (_, ValueRef::Map(map)) => {
            let mut result = Ok(());
            map.for_each(&mut |_, value| {
                if result.is_ok() {
                    result = check_value(pool, kind, value);
                }
            });
            result
        }
        _ => Ok(()),
    }
}
