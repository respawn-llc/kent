use crate::attention_contract::kent::api::workflow_task::{
    self as at, attention_notification_event::Payload, AttentionNotificationEvent,
};
use crate::settings::{DesktopLaunch, Notifications, SettingsOwner};
use crate::{attention_stream, AttentionNotificationActivation, AttentionNotificationState};
use serde::{Deserialize, Serialize};
use std::{
    collections::HashMap,
    sync::{LazyLock, OnceLock},
    time::Duration,
};
use tauri::{AppHandle, Emitter, Manager};
use tokio::sync::Mutex;

const DISPLAY: &str = "app://attention-display";
const DISMISS: &str = "app://attention-dismiss";
const INVALIDATE: &str = "app://attention-invalidate";
const RECONNECT_DELAY: Duration = Duration::from_secs(2);

#[derive(PartialEq, Debug)]
enum Surface {
    Native,
    Toast(String),
    Suppressed,
}

struct Window {
    label: String,
    focused: bool,
    ready: bool,
    picker: Option<Chat>,
}

fn dispatch(
    event: AttentionNotificationEvent,
    mode: &Notifications,
    windows: &[Window],
    native_capable: bool,
    deliver: impl FnOnce(Surface, Alert),
) {
    let Some(alert) = Alert::from_event(event) else {
        return;
    };
    let focused = windows.iter().find(|window| window.focused);
    if *mode == Notifications::Automatic
        && focused
            .and_then(|window| window.picker.as_ref())
            .is_some_and(|chat| alert.matches_prompt(chat))
    {
        deliver(Surface::Suppressed, alert);
    } else if native_capable
        && match mode {
            Notifications::Native => true,
            Notifications::Automatic => focused.is_none(),
            Notifications::InApp => false,
        }
    {
        deliver(Surface::Native, alert);
    } else if let Some(window) = focused
        .filter(|window| window.ready)
        .or_else(|| {
            windows
                .iter()
                .find(|window| window.ready && window.label == "main")
        })
        .or_else(|| windows.iter().find(|window| window.ready))
    {
        deliver(Surface::Toast(window.label.clone()), alert);
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Chat {
    #[serde(rename = "projectID")]
    project_id: String,
    #[serde(rename = "sessionID")]
    pub(super) session_id: String,
}

#[derive(Clone, Deserialize, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub(super) enum Target {
    SessionPrompt(Chat),
    TaskDetail {
        #[serde(rename = "taskID")]
        task_id: String,
        focus: Focus,
    },
}

#[derive(Clone, Deserialize, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub(super) enum Focus {
    Question {
        #[serde(rename = "askIDs")]
        ask_ids: Vec<String>,
    },
    Approval {
        #[serde(rename = "approvalID")]
        approval_id: String,
    },
    InterruptedCurrentNode,
}

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct Alert {
    id: String,
    revision: Option<u64>,
    title: String,
    body: Option<String>,
    target: Target,
    danger: bool,
}

static COPY: LazyLock<AttentionCopy> = LazyLock::new(|| {
    serde_json::from_str(include_str!("../../src/i18n/attentionEn.json"))
        .expect("Desktop attention translations")
});

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct AttentionCopy {
    session_ended: String,
    session_naming_failed: String,
    session_naming_failure_help: String,
    question_title: String,
    questions_title: String,
    approval_title: String,
    interrupted_current_node_title: String,
    question_fallback: String,
    approval_fallback: String,
    interrupted_current_node_fallback: String,
    interrupted_current_node_script_failed: String,
    interrupted_current_node_runtime_failed: String,
    interrupted_current_node_protocol_cap: String,
    context_selection_required: String,
}

impl TryFrom<at::AttentionNotificationTarget> for Target {
    type Error = &'static str;

    fn try_from(target: at::AttentionNotificationTarget) -> Result<Self, Self::Error> {
        use at::attention_notification_target::Target as Wire;
        use at::attention_notification_task_focus::Focus as WireFocus;
        match target.target.ok_or("Missing attention target")? {
            Wire::SessionPrompt(chat) => Ok(Self::SessionPrompt(Chat {
                project_id: chat.project_id,
                session_id: chat.session_id,
            })),
            Wire::WorkflowTask(task) => {
                let focus = match task
                    .focus
                    .into_option()
                    .and_then(|f| f.focus)
                    .ok_or("Missing Task attention focus")?
                {
                    WireFocus::Question(q) => Focus::Question { ask_ids: q.ask_ids },
                    WireFocus::Approval(a) => Focus::Approval {
                        approval_id: a.approval_id,
                    },
                    WireFocus::InterruptedCurrentNode(_) => Focus::InterruptedCurrentNode,
                };
                Ok(Self::TaskDetail {
                    task_id: task.task_id,
                    focus,
                })
            }
        }
    }
}

impl Alert {
    fn from_event(event: AttentionNotificationEvent) -> Option<Self> {
        match event.payload? {
            Payload::Pending(pending) => Self::pending(*pending)
                .map_err(|error| log("Invalid attention alert", error))
                .ok(),
            Payload::SessionTurnEnd(end) => {
                let name = end
                    .session_name
                    .or_else(|| end.short_id.map(|id| id.to_string()))
                    .unwrap_or_else(|| end.session_id.clone());
                Some(Self {
                    id: format!("session-turn-end-{}", event.sequence),
                    revision: None,
                    title: truncate(COPY.session_ended.replace("{{name}}", &name)),
                    body: nonempty(preview(&end.assistant_content)).map(truncate),
                    target: Target::SessionPrompt(Chat {
                        project_id: end.project_id,
                        session_id: end.session_id,
                    }),
                    danger: false,
                })
            }
            Payload::SessionNamingFailure(failure) => Some(Self {
                id: format!("session-naming-{}", event.sequence),
                revision: None,
                title: COPY.session_naming_failed.clone(),
                body: Some(COPY.session_naming_failure_help.clone()),
                target: Target::SessionPrompt(Chat {
                    project_id: failure.project_id,
                    session_id: failure.session_id,
                }),
                danger: true,
            }),
            Payload::Resolved(_) => None,
        }
    }

    fn pending(pending: at::AttentionNotification) -> Result<Self, &'static str> {
        use at::attention_notification::State;
        let target = pending
            .target
            .into_option()
            .ok_or("Missing pending attention target")?;
        let short_id = match target.target.as_ref() {
            Some(at::attention_notification_target::Target::WorkflowTask(task)) => {
                task.task_short_id.clone()
            }
            _ => None,
        };
        let (title, body) = match pending.state.ok_or("Missing pending attention state")? {
            State::Question(q) => (
                if q.display_count > 1 {
                    COPY.questions_title
                        .replace("{{count}}", &q.display_count.to_string())
                } else {
                    COPY.question_title.clone()
                },
                nonempty(q.preview).unwrap_or_else(|| COPY.question_fallback.clone()),
            ),
            State::Approval(a) => approval_copy(a.message),
            State::WorkflowApproval(a) => approval_copy(a.message),
            State::InterruptedCurrentNode(state) => (
                COPY.interrupted_current_node_title.clone(),
                state
                    .message
                    .and_then(nonempty)
                    .unwrap_or_else(|| interruption_copy(state.reason.as_deref()).clone()),
            ),
        };
        Ok(Self {
            id: id_key(
                pending
                    .id
                    .as_option()
                    .ok_or("Missing pending attention ID")?,
            )?,
            revision: Some(pending.revision),
            title: short_id.map_or_else(|| title.clone(), |id| format!("{id}: {title}")),
            body: Some(body),
            target: target.try_into()?,
            danger: false,
        })
    }

    fn activation(&self) -> AttentionNotificationActivation {
        AttentionNotificationActivation {
            id: self.id.clone(),
            target: self.target.clone(),
        }
    }

    fn matches_prompt(&self, chat: &Chat) -> bool {
        self.revision.is_some()
            && matches!(&self.target, Target::SessionPrompt(target) if target == chat)
    }
}

fn id_key(id: &at::AttentionNotificationID) -> Result<String, &'static str> {
    use at::AttentionNotificationKind as Kind;
    let kind = match id.kind.as_known() {
        Some(Kind::Question) => "question",
        Some(Kind::Approval) => "approval",
        Some(Kind::WorkflowApproval) => "workflow_approval",
        Some(Kind::InterruptedCurrentNode) => "interrupted_current_node",
        _ => return Err("Unknown attention ID kind"),
    };
    Ok(format!(
        "k{}_{}u{}_{}",
        kind.len(),
        kind,
        id.uuid.encode_utf16().count(),
        id.uuid
    ))
}

fn nonempty(value: String) -> Option<String> {
    let trimmed = value.trim();
    (!trimmed.is_empty()).then(|| trimmed.to_owned())
}

fn approval_copy(message: Option<String>) -> (String, String) {
    (
        COPY.approval_title.clone(),
        message
            .and_then(nonempty)
            .unwrap_or_else(|| COPY.approval_fallback.clone()),
    )
}

fn interruption_copy(reason: Option<&str>) -> &'static String {
    match reason {
        Some("context_selection_required") => &COPY.context_selection_required,
        Some("workflow_protocol_violation_cap") => &COPY.interrupted_current_node_protocol_cap,
        Some("workflow_runtime_start_failed") => &COPY.interrupted_current_node_runtime_failed,
        Some(
            "workflow_script_completion_failed"
            | "workflow_script_execution_failed"
            | "workflow_script_failed",
        ) => &COPY.interrupted_current_node_script_failed,
        _ => &COPY.interrupted_current_node_fallback,
    }
}

fn preview(markdown: &str) -> String {
    use pulldown_cmark::{Event, Options, Parser, TagEnd};
    let mut text = String::new();
    for event in Parser::new_ext(
        markdown,
        Options::ENABLE_STRIKETHROUGH | Options::ENABLE_TABLES | Options::ENABLE_TASKLISTS,
    ) {
        match event {
            Event::Text(value) | Event::Code(value) => text.push_str(&value),
            Event::SoftBreak | Event::HardBreak | Event::Rule => text.push(' '),
            Event::End(
                TagEnd::Paragraph
                | TagEnd::Heading(_)
                | TagEnd::BlockQuote(_)
                | TagEnd::CodeBlock
                | TagEnd::Item
                | TagEnd::TableCell
                | TagEnd::TableRow,
            ) => text.push(' '),
            _ => {}
        }
        if text.chars().take(81).count() > 80 {
            // The preview needs at most 80 code points after whitespace is collapsed.
            let flattened = text.split_whitespace().collect::<Vec<_>>().join(" ");
            if flattened.chars().take(81).count() > 80 {
                return flattened;
            }
        }
    }
    text.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn truncate(value: String) -> String {
    let mut chars = value.char_indices();
    let boundary = chars.nth(77).map(|(index, _)| index);
    match boundary {
        Some(index) if chars.nth(2).is_some() => format!("{}...", &value[..index]),
        _ => value,
    }
}

#[derive(Default)]
pub(super) struct Owner {
    observation: OnceLock<tauri::async_runtime::JoinHandle<()>>,
    delivery: Mutex<Delivery>,
}

#[derive(Default)]
struct Delivery {
    pending: HashMap<String, Active>,
    pages: HashMap<String, Page>,
}

struct Active {
    revision: u64,
    prompt: Option<Chat>,
    surface: Option<Shown>,
}

#[derive(Default)]
struct Page {
    ready: bool,
    picker: Option<Chat>,
}

enum Shown {
    Toast(String),
    Native(u32),
}

impl Owner {
    pub(super) fn start(&self, app: &AppHandle) {
        let launch = app.state::<DesktopLaunch>();
        let Some(address) = launch
            .active_address
            .lock()
            .expect("Desktop address lock")
            .clone()
        else {
            log(
                "Could not start attention",
                "No active Desktop server address",
            );
            return;
        };
        self.observation.get_or_init(|| {
            let app = app.clone();
            tauri::async_runtime::spawn(async move {
                loop {
                    let end = attention_stream::observe(
                        address.as_str(),
                        |event| {
                            let app = app.clone();
                            async move { app.state::<Owner>().receive(&app, event).await }
                        },
                        |reason| log("Rejected attention frame", &reason.to_string()),
                    )
                    .await;
                    if !end.completed() {
                        log("Attention observation ended", &end.to_string());
                    }
                    if !end.transient() {
                        break;
                    }
                    tokio::time::sleep(RECONNECT_DELAY).await;
                }
            })
        });
    }

    pub(super) fn stop(&self) {
        if let Some(observation) = self.observation.get() {
            observation.abort();
        }
    }

    async fn receive(&self, app: &AppHandle, event: AttentionNotificationEvent) {
        let mut delivery = self.delivery.lock().await;
        match event.payload.as_ref() {
            Some(Payload::Resolved(resolved)) => {
                report("Invalidate attention", app.emit(INVALIDATE, ()));
                if let Some(id) = resolved.id.as_option() {
                    match id_key(id) {
                        Ok(id) => delivery.clear(app, &id),
                        Err(error) => log("Invalid resolved attention alert", error),
                    }
                }
                return;
            }
            Some(Payload::Pending(_)) => report("Invalidate attention", app.emit(INVALIDATE, ())),
            _ => {}
        }
        let Some(mode) = mode(app) else { return };
        let windows = app
            .webview_windows()
            .into_iter()
            .filter_map(|(label, window)| {
                let page = delivery.pages.get(&label);
                visible(&window).then(|| Window {
                    label,
                    focused: focused(&window),
                    ready: page.is_some_and(|page| page.ready),
                    picker: page
                        .filter(|page| page.ready)
                        .and_then(|page| page.picker.clone()),
                })
            })
            .collect::<Vec<_>>();
        let native_capable = cfg!(any(
            target_os = "macos",
            target_os = "linux",
            target_os = "windows"
        ));
        let mut selected = None;
        dispatch(event, &mode, &windows, native_capable, |surface, alert| {
            selected = Some((surface, alert))
        });
        if let Some((surface, alert)) = selected {
            delivery.show(app, surface, alert).await;
        }
    }

    pub(super) fn window_changed(app: AppHandle, label: String, closed: bool) {
        tauri::async_runtime::spawn(async move {
            let owner = app.state::<Self>();
            let mut delivery = owner.delivery.lock().await;
            if closed {
                delivery.pages.remove(&label);
                delivery.pending.retain(|_, record|
                    !matches!(&record.surface, Some(Shown::Toast(owner)) if owner == &label)
                );
            } else {
                delivery.retract_focused_prompt(&app, &label);
            }
        });
    }
}

impl Delivery {
    async fn show(&mut self, app: &AppHandle, surface: Surface, alert: Alert) {
        if let Some(revision) = alert.revision {
            if let Some(current) = self.pending.get_mut(&alert.id) {
                if revision <= current.revision {
                    return;
                }
                if current.surface.is_none() {
                    current.revision = revision;
                    return;
                }
            }
            self.clear(app, &alert.id);
        }
        let shown = match surface {
            Surface::Toast(label) => app
                .emit_to(tauri::EventTarget::webview_window(&label), DISPLAY, &alert)
                .map(|()| Some(Shown::Toast(label)))
                .map_err(|error| error.to_string()),
            Surface::Native => {
                match crate::attention_native_notification_permission_state().await {
                    Ok(crate::AttentionNotificationPermission::Granted) => {
                        let state = app.state::<AttentionNotificationState>();
                        crate::deliver_attention_notification(
                            app.clone(),
                            &state,
                            alert.activation(),
                            &alert.title,
                            alert.body.as_deref(),
                        )
                        .map(|id| Some(Shown::Native(id)))
                    }
                    Ok(permission) => {
                        Err(format!("Native notification permission is {permission:?}"))
                    }
                    Err(error) => Err(error),
                }
            }
            Surface::Suppressed => Ok(None),
        };
        let surface = shown.unwrap_or_else(|error| {
            log("Deliver attention notification", &error);
            None
        });
        if let Some(revision) = alert.revision {
            let prompt = match alert.target {
                Target::SessionPrompt(chat) => Some(chat),
                Target::TaskDetail { .. } => None,
            };
            self.pending.insert(
                alert.id,
                Active {
                    revision,
                    prompt,
                    surface,
                },
            );
        }
    }

    fn clear(&mut self, app: &AppHandle, id: &str) {
        Self::dismiss(
            app,
            id,
            self.pending.remove(id).and_then(|record| record.surface),
        );
    }

    fn dismiss(app: &AppHandle, id: &str, surface: Option<Shown>) {
        match surface {
            Some(Shown::Toast(label)) => report(
                "Dismiss attention toast",
                app.emit_to(tauri::EventTarget::webview_window(label), DISMISS, id),
            ),
            Some(Shown::Native(backend_id)) => report(
                "Dismiss system attention",
                crate::remove_attention_notification_backend(&app.state(), backend_id),
            ),
            None => {}
        }
    }

    fn retract_focused_prompt(&mut self, app: &AppHandle, label: &str) {
        let Some(chat) = self
            .pages
            .get(label)
            .filter(|page| page.ready)
            .and_then(|page| page.picker.as_ref())
        else {
            return;
        };
        let Some(window) = app.get_webview_window(label) else {
            return;
        };
        if !visible(&window) || !focused(&window) || mode(app) != Some(Notifications::Automatic) {
            return;
        }
        for (id, record) in &mut self.pending {
            if record.prompt.as_ref() == Some(chat) {
                Self::dismiss(app, id, record.surface.take());
            }
        }
    }
}

#[tauri::command]
pub(super) async fn attention_window_ready(window: tauri::WebviewWindow) {
    let owner = window.state::<Owner>();
    let mut delivery = owner.delivery.lock().await;
    delivery
        .pages
        .entry(window.label().to_owned())
        .or_default()
        .ready = true;
    delivery.retract_focused_prompt(window.app_handle(), window.label());
}

#[tauri::command]
pub(super) async fn attention_chat_display(
    window: tauri::WebviewWindow,
    chat: Option<Chat>,
    picker: bool,
) {
    let owner = window.state::<Owner>();
    let mut delivery = owner.delivery.lock().await;
    delivery
        .pages
        .entry(window.label().to_owned())
        .or_default()
        .picker = chat.filter(|_| picker);
    delivery.retract_focused_prompt(window.app_handle(), window.label());
}

#[tauri::command]
pub(super) async fn attention_toast_closed(
    window: tauri::WebviewWindow,
    activation: AttentionNotificationActivation,
    revision: Option<u64>,
    clicked: bool,
) {
    if let Some(revision) = revision {
        let owner = window.state::<Owner>();
        let mut delivery = owner.delivery.lock().await;
        let Some(record) = delivery.pending.get_mut(&activation.id) else {
            return;
        };
        if record.revision != revision
            || !matches!(&record.surface, Some(Shown::Toast(label)) if label == window.label())
        {
            return;
        }
        record.surface = None;
    }
    if clicked {
        crate::main_window::activate(window.app_handle(), activation);
    }
}

fn mode(app: &AppHandle) -> Option<Notifications> {
    app.state::<SettingsOwner>()
        .read(app)
        .map(|settings| settings.notifications)
        .map_err(|error| log("Read attention settings", &format!("{error:?}")))
        .ok()
}

fn visible(window: &tauri::WebviewWindow) -> bool {
    window.is_visible().unwrap_or_else(|error| {
        log("Read attention window visibility", &error.to_string());
        false
    })
}

fn focused(window: &tauri::WebviewWindow) -> bool {
    window.is_focused().unwrap_or_else(|error| {
        log("Read attention window focus", &error.to_string());
        false
    })
}

fn report(context: &str, result: Result<(), impl std::fmt::Display>) {
    if let Err(error) = result {
        log(context, &error.to_string());
    }
}

fn log(message: &str, cause: &str) {
    let occurred_at = time::OffsetDateTime::now_utc()
        .format(&time::format_description::well_known::Rfc3339)
        .expect("UTC log timestamp");
    let entry = serde_json::json!({
        "level": "warn", "message": message, "context": { "cause": cause }, "occurredAt": occurred_at
    });
    if let Err(error) = crate::append_gui_log(entry.to_string()) {
        eprintln!("{message}: {cause} (write GUI log: {error})");
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::attention_contract::kent::api::{
        attention::SessionTurnEnd, workflow_task::attention_notification_event::Payload,
    };

    fn dispatch_turn(mode: Notifications, focused: Option<&str>) -> Vec<Surface> {
        let event = AttentionNotificationEvent {
            sequence: 1,
            payload: Some(Payload::SessionTurnEnd(Box::new(SessionTurnEnd {
                session_id: "3cfd446e-3747-4073-a06c-17fe9e26f014".into(),
                project_id: "project".into(),
                assistant_content: "Finished".into(),
                ..Default::default()
            }))),
            ..Default::default()
        };
        let windows = ["chat-a", "chat-b"].map(|label| Window {
            label: label.into(),
            focused: focused == Some(label),
            ready: true,
            picker: None,
        });
        let mut outputs = Vec::new();
        dispatch(event, &mode, &windows, true, |surface, _| {
            outputs.push(surface)
        });
        outputs
    }

    #[test]
    fn automatic_delivers_once_to_the_focused_popup_without_main() {
        assert_eq!(
            dispatch_turn(Notifications::Automatic, Some("chat-b")),
            [Surface::Toast("chat-b".into())]
        );
    }

    #[test]
    fn automatic_delivers_once_to_the_os_with_only_unfocused_popups() {
        assert_eq!(
            dispatch_turn(Notifications::Automatic, None),
            [Surface::Native]
        );
    }

    #[test]
    fn native_delivers_once_to_the_os_even_with_a_focused_popup() {
        assert_eq!(
            dispatch_turn(Notifications::Native, Some("chat-b")),
            [Surface::Native]
        );
    }
}
