use crate::attention_contract::kent::api::workflow_task::{
    self as at, attention_notification_event::Payload, AttentionNotificationEvent,
};
use crate::settings::{DesktopLaunch, Notifications, SettingsOwner};
use crate::{attention_stream, os_notifications, AttentionNotificationActivation};
#[cfg(not(test))]
use os_notifications::send as send_system;
use serde::{Deserialize, Serialize};
use std::{
    collections::HashMap,
    sync::{LazyLock, Mutex as RegistryLock, OnceLock},
    time::Duration,
};
use tauri::{AppHandle, Emitter, Manager};
#[cfg(test)]
use tests::send_system;
use tokio::sync::Mutex;

const RECONNECT_DELAY: Duration = Duration::from_secs(2);

#[derive(PartialEq, Debug)]
enum Surface {
    Native,
    Toast(String, ReceiverKey),
    Suppressed,
}

struct Window {
    label: String,
    focused: bool,
    receiver: Option<ReceiverKey>,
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
        toast_window(windows).and_then(|window| {
            window
                .receiver
                .as_ref()
                .map(|key| Surface::Toast(window.label.clone(), key.clone()))
        })
    }
}

fn toast_window(windows: &[Window]) -> Option<&Window> {
    windows
        .iter()
        .filter(|window| window.receiver.is_some())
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
    let mut has_html = false;
    for event in Parser::new_ext(
        markdown,
        Options::ENABLE_STRIKETHROUGH | Options::ENABLE_TABLES | Options::ENABLE_TASKLISTS,
    ) {
        match event {
            Event::Text(value) | Event::Code(value) => {
                for character in value.chars() {
                    match character {
                        '&' => text.push_str("&amp;"),
                        '<' => text.push_str("&lt;"),
                        '>' => text.push_str("&gt;"),
                        _ => text.push(character),
                    }
                }
            }
            Event::Html(value) | Event::InlineHtml(value) => {
                has_html = true;
                text.push_str(&value);
            }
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
    }
    let fragment = dom_query::Document::fragment(text.as_str());
    let text = if has_html {
        fragment.select("script, style, template").remove();
        fragment.formatted_text()
    } else {
        fragment.text()
    };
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
    receivers: Receivers,
}

#[derive(Default)]
struct Delivery {
    pending: HashMap<String, Active>,
    next_presentation: u64,
}

struct Active {
    revision: u64,
    prompt: Option<Chat>,
    surface: Option<Shown>,
}

struct Receiver {
    key: ReceiverKey,
    picker: Option<Chat>,
}

type ReceiverKey = String;

#[derive(Default)]
struct Receivers(RegistryLock<HashMap<String, Receiver>>);

impl Receivers {
    fn lock(&self) -> std::sync::MutexGuard<'_, HashMap<String, Receiver>> {
        self.0.lock().expect("Attention receiver registry")
    }

    fn send<R: tauri::Runtime>(
        &self,
        app: &AppHandle<R>,
        label: &str,
        key: &str,
        event: WindowEvent,
    ) -> Result<bool, String> {
        if !self
            .lock()
            .get(label)
            .is_some_and(|receiver| receiver.key == key)
        {
            return Ok(false);
        }
        app.emit_to(tauri::EventTarget::webview_window(label), key, event)
            .map_err(|error| error.to_string())?;
        Ok(true)
    }

    fn windows(&self, app: &AppHandle) -> Vec<Window> {
        app.webview_windows()
            .into_iter()
            .filter_map(|(label, window)| {
                visible(&window).then(|| {
                    let focused = focused(&window);
                    let receivers = self.lock();
                    let receiver = receivers.get(&label);
                    Window {
                        receiver: receiver.map(|value| value.key.clone()),
                        picker: receiver.and_then(|value| value.picker.clone()),
                        label,
                        focused,
                    }
                })
            })
            .collect()
    }

    fn invalidate(&self, app: &AppHandle) {
        let targets: Vec<_> = self
            .lock()
            .iter()
            .map(|(label, receiver)| (label.clone(), receiver.key.clone()))
            .collect();
        for (label, key) in targets {
            report(
                "Invalidate attention",
                self.send(app, &label, &key, WindowEvent::Invalidate)
                    .map(|_| ()),
            );
        }
    }
}

enum Shown {
    Toast {
        label: String,
        receiver: ReceiverKey,
        presentation: String,
    },
    Native,
}

#[derive(Clone, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub(super) enum WindowEvent {
    Display { alert: Toast },
    Dismiss { presentation: String },
    Invalidate,
    Failed { failure: attention_stream::Failure },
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
                    let owner = app.state::<Owner>();
                    owner.discard_inactive(&app).await;
                    if !recovering || !end.transient() {
                        owner.report_failure(&app, end.failure());
                        break;
                    }
                    tokio::time::sleep(RECONNECT_DELAY).await;
                }
            })
        });
    }

    fn report_failure(&self, app: &AppHandle, failure: attention_stream::Failure) {
        let windows = self.receivers.windows(app);
        let Some(window) = toast_window(&windows) else {
            return;
        };
        let key = window
            .receiver
            .as_deref()
            .expect("selected an attention receiver");
        report(
            "Show attention failure",
            self.receivers
                .send(app, &window.label, key, WindowEvent::Failed { failure })
                .map(|_| ()),
        );
    }

    async fn discard_inactive(&self, app: &AppHandle) {
        let mut delivery = self.delivery.lock().await;
        let receivers = self.receivers.lock();
        delivery.pending.retain(|id, record| match &record.surface {
            Some(Shown::Toast {
                label, receiver, ..
            }) => receivers
                .get(label)
                .is_some_and(|current| current.key == *receiver),
            Some(Shown::Native) => os_notifications::is_active(app, id),
            None => false,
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
                self.receivers.invalidate(app);
                if let Some(id) = resolved.id.as_option() {
                    match id_key(id) {
                        Ok(id) => {
                            if let Err(error) = delivery.clear(app, &self.receivers, &id).await {
                                delivery_failed("Dismiss resolved attention", &error);
                            }
                        }
                        Err(error) => log("Invalid resolved attention alert", error),
                    }
                }
                return;
            }
            Some(Payload::Pending(_)) => self.receivers.invalidate(app),
            _ => {}
        }
        let Some(mode) = mode(app) else { return };
        let windows = self.receivers.windows(app);
        let native_capable = cfg!(any(
            target_os = "macos",
            target_os = "linux",
            target_os = "windows"
        ));
        delivery
            .dispatch(app, &self.receivers, event, &mode, &windows, native_capable)
            .await;
    }

    pub(super) fn window_closed(app: &AppHandle, label: &str) {
        Self::remove_receiver(app, label, None);
    }

    fn remove_receiver(app: &AppHandle, label: &str, expected: Option<&str>) {
        let owner = app.state::<Self>();
        let removed = {
            let mut receivers = owner.receivers.lock();
            if expected.is_some_and(|key| {
                !receivers
                    .get(label)
                    .is_some_and(|receiver| receiver.key == key)
            }) {
                return;
            }
            receivers.remove(label)
        };
        if let Some(receiver) = removed {
            Self::retire_presentations(app, receiver.key);
        }
    }

    fn retire_presentations(app: &AppHandle, key: ReceiverKey) {
        let app = app.clone();
        tauri::async_runtime::spawn(async move {
            app.state::<Self>().delivery.lock().await.pending.retain(|_, record| {
                !matches!(&record.surface, Some(Shown::Toast { receiver, .. }) if receiver == &key)
            });
        });
    }

    pub(super) fn window_focused(app: AppHandle, label: String) {
        tauri::async_runtime::spawn(async move {
            let owner = app.state::<Self>();
            owner
                .delivery
                .lock()
                .await
                .retract_focused_prompt(&app, &owner.receivers, &label)
                .await;
        });
    }
}

impl Delivery {
    async fn dispatch<R: tauri::Runtime>(
        &mut self,
        app: &AppHandle<R>,
        receivers: &Receivers,
        event: AttentionNotificationEvent,
        mode: &Notifications,
        windows: &[Window],
        native_capable: bool,
    ) {
        let Some(alert) = Alert::from_event(event) else {
            return;
        };
        let Some(surface) = select_surface(&alert, mode, windows, native_capable) else {
            return;
        };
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
            if let Err(error) = self.clear(app, receivers, &alert.id).await {
                log("Dismiss previous attention notification", &error);
            }
        }
        let shown = self.present(app, receivers, surface, &alert).await;
        let surface = shown.unwrap_or_else(|error| {
            delivery_failed("Deliver attention notification", &error);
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

    async fn present<R: tauri::Runtime>(
        &mut self,
        app: &AppHandle<R>,
        receivers: &Receivers,
        surface: Surface,
        alert: &Alert,
    ) -> Result<Option<Shown>, String> {
        match surface {
            Surface::Toast(label, receiver) => {
                self.next_presentation += 1;
                let presentation = self.next_presentation.to_string();
                let delivered = receivers.send(
                    app,
                    &label,
                    &receiver,
                    WindowEvent::Display {
                        alert: Toast {
                            activation: alert.activation(),
                            presentation: presentation.clone(),
                            persistent: alert.revision.is_some(),
                            title: alert.title.clone(),
                            body: alert.body.clone(),
                            danger: alert.danger,
                        },
                    },
                )?;
                Ok(delivered.then_some(Shown::Toast {
                    label,
                    receiver,
                    presentation,
                }))
            }
            Surface::Native => {
                Ok(
                    send_system(app, alert.activation(), &alert.title, alert.body.as_deref())
                        .await?
                        .then_some(Shown::Native),
                )
            }
            Surface::Suppressed => Ok(None),
        }
    }

    async fn clear<R: tauri::Runtime>(
        &mut self,
        app: &AppHandle<R>,
        receivers: &Receivers,
        id: &str,
    ) -> Result<(), String> {
        if let Some(record) = self.pending.remove(id) {
            Self::dismiss(app, receivers, id, record.surface.as_ref()).await?;
        }
        Ok(())
    }

    async fn dismiss<R: tauri::Runtime>(
        app: &AppHandle<R>,
        receivers: &Receivers,
        id: &str,
        surface: Option<&Shown>,
    ) -> Result<(), String> {
        match surface {
            Some(Shown::Toast {
                label,
                receiver,
                presentation,
            }) => receivers
                .send(
                    app,
                    label,
                    receiver,
                    WindowEvent::Dismiss {
                        presentation: presentation.clone(),
                    },
                )
                .map(|_| ()),
            Some(Shown::Native) => os_notifications::dismiss(app, id).await,
            None => Ok(()),
        }
    }

    async fn retract_focused_prompt(
        &mut self,
        app: &AppHandle,
        receivers: &Receivers,
        label: &str,
    ) {
        let picker = receivers
            .lock()
            .get(label)
            .and_then(|receiver| receiver.picker.clone());
        let Some(chat) = picker else { return };
        let Some(window) = app.get_webview_window(label) else {
            return;
        };
        if !visible(&window) || !focused(&window) || mode(app) != Some(Notifications::Automatic) {
            return;
        }
        for (id, record) in &mut self.pending {
            if record.prompt.as_ref() == Some(&chat) {
                if let Err(error) =
                    Self::dismiss(app, receivers, id, record.surface.take().as_ref()).await
                {
                    delivery_failed("Retract attention for focused picker", &error);
                }
            }
        }
    }
}

#[derive(Clone, Serialize)]
pub(super) struct Toast {
    #[serde(flatten)]
    activation: AttentionNotificationActivation,
    presentation: String,
    persistent: bool,
    title: String,
    body: Option<String>,
    danger: bool,
}

#[tauri::command]
pub(super) fn register_attention_receiver(
    window: tauri::WebviewWindow,
    key: ReceiverKey,
    picker: Option<Chat>,
) {
    let owner = window.state::<Owner>();
    let previous = owner
        .receivers
        .lock()
        .insert(window.label().to_owned(), Receiver { key, picker });
    if let Some(previous) = previous {
        Owner::retire_presentations(window.app_handle(), previous.key);
    }
    Owner::window_focused(window.app_handle().clone(), window.label().to_owned());
}

#[tauri::command]
pub(super) fn unregister_attention_receiver(window: tauri::WebviewWindow, key: ReceiverKey) {
    Owner::remove_receiver(window.app_handle(), window.label(), Some(&key));
}

#[tauri::command]
pub(super) fn attention_picker_display(
    window: tauri::WebviewWindow,
    key: ReceiverKey,
    picker: Option<Chat>,
) {
    let owner = window.state::<Owner>();
    if let Some(receiver) = owner
        .receivers
        .lock()
        .get_mut(window.label())
        .filter(|receiver| receiver.key == key)
    {
        receiver.picker = picker;
    } else {
        return;
    }
    Owner::window_focused(window.app_handle().clone(), window.label().to_owned());
}

#[tauri::command]
pub(super) async fn attention_toast_closed(
    window: tauri::WebviewWindow,
    activation: AttentionNotificationActivation,
    key: ReceiverKey,
    persistent: bool,
    presentation: String,
    clicked: bool,
) {
    let owner = window.state::<Owner>();
    if !owner
        .receivers
        .lock()
        .get(window.label())
        .is_some_and(|receiver| receiver.key == key)
    {
        return;
    }
    if persistent {
        let mut delivery = owner.delivery.lock().await;
        let Some(record) = delivery.pending.get_mut(&activation.id) else {
            return;
        };
        if !matches!(&record.surface, Some(Shown::Toast { receiver, presentation: current, .. })
            if receiver == &key && current == &presentation)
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

fn delivery_failed(context: &str, error: &str) {
    log(context, error);
    debug_assert!(false, "{context}: {error}");
}

pub(super) fn log(message: &str, cause: &str) {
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
    use tauri::Listener;

    #[derive(Debug, PartialEq)]
    enum DeliveryOutput {
        Native,
        Toast(&'static str),
    }

    #[derive(Default)]
    struct Output(RegistryLock<Vec<DeliveryOutput>>);

    pub(super) async fn send_system<R: tauri::Runtime>(
        app: &AppHandle<R>,
        _activation: AttentionNotificationActivation,
        _title: &str,
        body: Option<&str>,
    ) -> Result<bool, String> {
        assert_eq!(body, Some("before after Checks passed."));
        app.state::<Output>()
            .0
            .lock()
            .unwrap()
            .push(DeliveryOutput::Native);
        Ok(true)
    }

    async fn dispatch_turn(mode: Notifications, focused: Option<&str>) -> Vec<DeliveryOutput> {
        let event = AttentionNotificationEvent {
            sequence: 1,
            payload: Some(Payload::SessionTurnEnd(Box::new(SessionTurnEnd {
                session_id: "3cfd446e-3747-4073-a06c-17fe9e26f014".into(),
                project_id: "project".into(),
                assistant_content: "before <style>p{display:none}</style> <script>example()</script> after\n\n<div>Checks passed.</div>".into(),
                ..Default::default()
            }))),
            ..Default::default()
        };
        let app = tauri::test::mock_app();
        app.manage(Output::default());
        let receivers = Receivers::default();
        let windows = ["chat-a", "chat-b"].map(|label| {
            let popup = tauri::WebviewWindowBuilder::new(&app, label, tauri::WebviewUrl::default())
                .build()
                .unwrap();
            let key = format!("attention-test-{label}");
            let handle = app.handle().clone();
            popup.listen(&key, move |message| {
                let event: serde_json::Value = serde_json::from_str(message.payload()).unwrap();
                assert_eq!(event["alert"]["body"], "before after Checks passed.");
                handle
                    .state::<Output>()
                    .0
                    .lock()
                    .unwrap()
                    .push(DeliveryOutput::Toast(label));
            });
            receivers.lock().insert(
                label.into(),
                Receiver {
                    key: key.clone(),
                    picker: None,
                },
            );
            Window {
                label: label.into(),
                focused: focused == Some(label),
                receiver: Some(key),
                picker: None,
            }
        });
        Delivery::default()
            .dispatch(app.handle(), &receivers, event, &mode, &windows, true)
            .await;
        let output = std::mem::take(&mut *app.state::<Output>().0.lock().unwrap());
        output
    }

    #[tokio::test]
    async fn automatic_delivers_once_to_the_focused_popup_without_main() {
        assert_eq!(
            dispatch_turn(Notifications::Automatic, Some("chat-b")).await,
            [DeliveryOutput::Toast("chat-b")]
        );
    }

    #[tokio::test]
    async fn automatic_delivers_once_to_the_os_with_only_unfocused_popups() {
        assert_eq!(
            dispatch_turn(Notifications::Automatic, None).await,
            [DeliveryOutput::Native]
        );
    }

    #[tokio::test]
    async fn native_delivers_once_to_the_os_even_with_a_focused_popup() {
        assert_eq!(
            dispatch_turn(Notifications::Native, Some("chat-b")).await,
            [DeliveryOutput::Native]
        );
    }
}
