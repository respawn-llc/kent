use crate::attention_contract::kent::api::workflow_task::{
    self as at, attention_notification_event::Payload, AttentionNotificationEvent,
};
use crate::settings::{DesktopLaunch, Notifications, SettingsOwner};
use crate::{attention_stream, os_notifications, AttentionNotificationActivation};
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
const FAILED: &str = "app://attention-failed";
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

fn select_surface(
    alert: &Alert,
    mode: &Notifications,
    windows: &[Window],
    native_capable: bool,
) -> Option<Surface> {
    let focused = windows.iter().find(|window| window.focused);
    if *mode == Notifications::Automatic
        && focused
            .and_then(|window| window.picker.as_ref())
            .is_some_and(|chat| alert.matches_prompt(chat))
    {
        Some(Surface::Suppressed)
    } else if native_capable
        && match mode {
            Notifications::Native => true,
            Notifications::Automatic => focused.is_none(),
            Notifications::InApp => false,
        }
    {
        Some(Surface::Native)
    } else {
        toast_window(windows).map(|window| Surface::Toast(window.label.clone()))
    }
}

fn toast_window(windows: &[Window]) -> Option<&Window> {
    windows
        .iter()
        .filter(|window| window.ready)
        .min_by_key(|window| {
            if window.focused {
                0
            } else if window.label == "main" {
                1
            } else {
                2
            }
        })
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
    interruption_reason_copy: HashMap<String, String>,
    interruption_copy: HashMap<String, String>,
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
    let kind = id
        .kind
        .as_known()
        .filter(|kind| *kind != Kind::Unspecified)
        .ok_or("Unknown attention ID kind")?;
    Ok(format!("{}:{}", kind as i32, id.uuid))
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
    reason
        .and_then(|reason| COPY.interruption_reason_copy.get(reason.trim()))
        .map(|key| &COPY.interruption_copy[key])
        .unwrap_or(&COPY.interrupted_current_node_fallback)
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
    next_presentation: u64,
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
    Toast { label: String, presentation: String },
    Native,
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
                let mut recovering = false;
                loop {
                    let end = attention_stream::observe(
                        address.as_str(),
                        || recovering = true,
                        |event| {
                            let app = app.clone();
                            async move { app.state::<Owner>().receive(&app, event).await }
                        },
                        |reason| log("Rejected attention frame", &reason.to_string()),
                    )
                    .await;
                    if end.completed() {
                        break;
                    }
                    let cause = end.to_string();
                    log("Attention observation ended", &cause);
                    if !recovering || !end.transient() {
                        app.state::<Owner>().report_failure(&app).await;
                        break;
                    }
                    tokio::time::sleep(RECONNECT_DELAY).await;
                }
            })
        });
    }

    async fn report_failure(&self, app: &AppHandle) {
        let delivery = self.delivery.lock().await;
        let windows = delivery.windows(app);
        if let Some(window) = toast_window(&windows) {
            report(
                "Show attention failure",
                app.emit_to(
                    tauri::EventTarget::webview_window(&window.label),
                    FAILED,
                    (),
                ),
            );
        }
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
                        Ok(id) => delivery.clear(app, &id).await,
                        Err(error) => log("Invalid resolved attention alert", error),
                    }
                }
                return;
            }
            Some(Payload::Pending(_)) => report("Invalidate attention", app.emit(INVALIDATE, ())),
            _ => {}
        }
        let Some(mode) = mode(app) else { return };
        let windows = delivery.windows(app);
        let native_capable = cfg!(any(
            target_os = "macos",
            target_os = "linux",
            target_os = "windows"
        ));
        delivery
            .dispatch(app, event, &mode, &windows, native_capable)
            .await;
    }

    pub(super) fn window_changed(app: AppHandle, label: String, closed: bool) {
        tauri::async_runtime::spawn(async move {
            let owner = app.state::<Self>();
            let mut delivery = owner.delivery.lock().await;
            if closed {
                delivery.pages.remove(&label);
                delivery.pending.retain(|_, record|
                    !matches!(&record.surface, Some(Shown::Toast { label: owner, .. }) if owner == &label)
                );
            } else {
                delivery.retract_focused_prompt(&app, &label).await;
            }
        });
    }
}

impl Delivery {
    async fn dispatch(
        &mut self,
        host: &impl DeliveryHost,
        event: AttentionNotificationEvent,
        mode: &Notifications,
        windows: &[Window],
        native_capable: bool,
    ) {
        if let Some(alert) = Alert::from_event(event) {
            if let Some(surface) = select_surface(&alert, mode, windows, native_capable) {
                self.show(host, surface, alert).await;
            }
        }
    }

    fn windows(&self, app: &AppHandle) -> Vec<Window> {
        app.webview_windows()
            .into_iter()
            .filter_map(|(label, window)| {
                let page = self.pages.get(&label);
                visible(&window).then(|| Window {
                    label,
                    focused: focused(&window),
                    ready: page.is_some_and(|page| page.ready),
                    picker: page
                        .filter(|page| page.ready)
                        .and_then(|page| page.picker.clone()),
                })
            })
            .collect()
    }

    async fn show(&mut self, host: &impl DeliveryHost, surface: Surface, alert: Alert) {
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
            self.clear(host, &alert.id).await;
        }
        let shown = match surface {
            Surface::Toast(label) => {
                self.next_presentation += 1;
                let presentation = self.next_presentation.to_string();
                host.show_toast(
                    &label,
                    Toast {
                        alert: &alert,
                        presentation: &presentation,
                    },
                )
                .map(|()| {
                    Some(Shown::Toast {
                        label,
                        presentation,
                    })
                })
            }
            Surface::Native => host
                .show_system(&alert)
                .await
                .map(|shown| shown.then_some(Shown::Native)),
            Surface::Suppressed => Ok(None),
        };
        let surface = shown.unwrap_or_else(|error| {
            log("Deliver attention notification", &error);
            if cfg!(debug_assertions) {
                panic!("Deliver attention notification: {error}");
            }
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

    async fn clear(&mut self, host: &impl DeliveryHost, id: &str) {
        Self::dismiss(
            host,
            id,
            self.pending.remove(id).and_then(|record| record.surface),
        )
        .await;
    }

    async fn dismiss(host: &impl DeliveryHost, id: &str, surface: Option<Shown>) {
        match surface {
            Some(Shown::Toast {
                label,
                presentation,
            }) => report(
                "Dismiss attention toast",
                host.dismiss_toast(&label, &presentation),
            ),
            Some(Shown::Native) => {
                report("Dismiss system attention", host.dismiss_system(id).await)
            }
            None => {}
        }
    }

    async fn retract_focused_prompt(&mut self, app: &AppHandle, label: &str) {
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
                Self::dismiss(app, id, record.surface.take()).await;
            }
        }
    }
}

#[derive(Clone, Serialize)]
struct Toast<'a> {
    #[serde(flatten)]
    alert: &'a Alert,
    presentation: &'a str,
}

trait DeliveryHost {
    fn show_toast(&self, label: &str, toast: Toast<'_>) -> Result<(), String>;
    async fn show_system(&self, alert: &Alert) -> Result<bool, String>;
    fn dismiss_toast(&self, label: &str, presentation: &str) -> Result<(), String>;
    async fn dismiss_system(&self, id: &str) -> Result<(), String>;
}

impl DeliveryHost for AppHandle {
    fn show_toast(&self, label: &str, toast: Toast<'_>) -> Result<(), String> {
        self.emit_to(tauri::EventTarget::webview_window(label), DISPLAY, toast)
            .map_err(|err| err.to_string())
    }

    async fn show_system(&self, alert: &Alert) -> Result<bool, String> {
        os_notifications::send(
            self,
            alert.activation(),
            &alert.title,
            alert.body.as_deref(),
        )
        .await
    }

    fn dismiss_toast(&self, label: &str, presentation: &str) -> Result<(), String> {
        self.emit_to(
            tauri::EventTarget::webview_window(label),
            DISMISS,
            presentation,
        )
        .map_err(|err| err.to_string())
    }

    async fn dismiss_system(&self, id: &str) -> Result<(), String> {
        os_notifications::dismiss(self, id).await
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
    delivery
        .retract_focused_prompt(window.app_handle(), window.label())
        .await;
}

#[tauri::command]
pub(super) async fn attention_picker_display(window: tauri::WebviewWindow, picker: Option<Chat>) {
    let owner = window.state::<Owner>();
    let mut delivery = owner.delivery.lock().await;
    delivery
        .pages
        .entry(window.label().to_owned())
        .or_default()
        .picker = picker;
    delivery
        .retract_focused_prompt(window.app_handle(), window.label())
        .await;
}

#[tauri::command]
pub(super) async fn attention_toast_closed(
    window: tauri::WebviewWindow,
    activation: AttentionNotificationActivation,
    persistent: bool,
    presentation: String,
    clicked: bool,
) {
    if persistent {
        let owner = window.state::<Owner>();
        let mut delivery = owner.delivery.lock().await;
        let Some(record) = delivery.pending.get_mut(&activation.id) else {
            return;
        };
        if !matches!(&record.surface, Some(Shown::Toast { label, presentation: current })
            if label == window.label() && current == &presentation)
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

    #[derive(Default)]
    struct RecordingHost(std::cell::RefCell<Vec<Surface>>);

    impl DeliveryHost for RecordingHost {
        fn show_toast(&self, label: &str, _: Toast<'_>) -> Result<(), String> {
            self.0.borrow_mut().push(Surface::Toast(label.into()));
            Ok(())
        }

        async fn show_system(&self, _: &Alert) -> Result<bool, String> {
            self.0.borrow_mut().push(Surface::Native);
            Ok(true)
        }

        fn dismiss_toast(&self, _: &str, _: &str) -> Result<(), String> {
            panic!("Fresh feedback should never dismiss another toast")
        }

        async fn dismiss_system(&self, _: &str) -> Result<(), String> {
            panic!("Fresh feedback should never dismiss a system notification")
        }
    }

    async fn dispatch_turn(mode: Notifications, focused: Option<&str>) -> Vec<Surface> {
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
        let host = RecordingHost::default();
        Delivery::default()
            .dispatch(&host, event, &mode, &windows, true)
            .await;
        host.0.into_inner()
    }

    #[tokio::test]
    async fn automatic_delivers_once_to_the_focused_popup_without_main() {
        assert_eq!(
            dispatch_turn(Notifications::Automatic, Some("chat-b")).await,
            [Surface::Toast("chat-b".into())]
        );
    }

    #[tokio::test]
    async fn automatic_delivers_once_to_the_os_with_only_unfocused_popups() {
        assert_eq!(
            dispatch_turn(Notifications::Automatic, None).await,
            [Surface::Native]
        );
    }

    #[tokio::test]
    async fn native_delivers_once_to_the_os_even_with_a_focused_popup() {
        assert_eq!(
            dispatch_turn(Notifications::Native, Some("chat-b")).await,
            [Surface::Native]
        );
    }
}
