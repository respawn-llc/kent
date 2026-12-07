use crate::attention_contract::kent::api::workflow_task::{
    self as at, attention_notification_event::Payload, AttentionNotificationEvent,
};
use crate::settings::{DesktopLaunch, Notifications, SettingsOwner};
use crate::{attention_stream, os_notifications, AttentionNotificationActivation};
use serde::{Deserialize, Serialize};
use std::{
    collections::HashMap,
    sync::{LazyLock, Mutex as RegistryLock, OnceLock},
    time::Duration,
};
use tauri::{ipc::Channel, AppHandle, Manager};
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
                .map(|key| Surface::Toast(window.label.clone(), key))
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
    for event in Parser::new_ext(
        markdown,
        Options::ENABLE_STRIKETHROUGH | Options::ENABLE_TABLES | Options::ENABLE_TASKLISTS,
    ) {
        match event {
            Event::Text(value) | Event::Code(value) => text.push_str(&value),
            Event::Html(value) => {
                let html = dom_query::Document::fragment(value.as_ref());
                html.select("script, style, template").remove();
                text.push_str(&html.formatted_text());
                text.push(' ');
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
    channel: Channel<WindowEvent>,
    picker: Option<Chat>,
}

type ReceiverKey = u32;

#[derive(Default)]
struct Receivers(RegistryLock<HashMap<String, Receiver>>);

impl Receivers {
    fn lock(&self) -> std::sync::MutexGuard<'_, HashMap<String, Receiver>> {
        self.0.lock().expect("Attention receiver registry")
    }

    fn send(&self, label: &str, key: ReceiverKey, event: WindowEvent) -> Result<bool, String> {
        let receivers = self.lock();
        let Some(receiver) = receivers
            .get(label)
            .filter(|receiver| receiver.channel.id() == key)
        else {
            return Ok(false);
        };
        receiver
            .channel
            .send(event)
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
                        receiver: receiver.map(|value| value.channel.id()),
                        picker: receiver.and_then(|value| value.picker.clone()),
                        label,
                        focused,
                    }
                })
            })
            .collect()
    }

    fn invalidate(&self) {
        for receiver in self.lock().values() {
            report(
                "Invalidate attention",
                receiver.channel.send(WindowEvent::Invalidate),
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

#[derive(Serialize)]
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
        let key = window.receiver.expect("selected an attention receiver");
        report(
            "Show attention failure",
            self.receivers
                .send(&window.label, key, WindowEvent::Failed { failure })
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
                .is_some_and(|current| current.channel.id() == *receiver),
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
                self.receivers.invalidate();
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
            Some(Payload::Pending(_)) => self.receivers.invalidate(),
            _ => {}
        }
        let Some(mode) = mode(app) else { return };
        let windows = self.receivers.windows(app);
        let native_capable = cfg!(any(
            target_os = "macos",
            target_os = "linux",
            target_os = "windows"
        ));
        let Some((alert, surface)) = plan_delivery(event, &mode, &windows, native_capable) else {
            return;
        };
        delivery.show(app, &self.receivers, surface, alert).await;
    }

    pub(super) fn window_closed(app: &AppHandle, label: &str) {
        // The lifecycle callback removes the old page's registration synchronously.
        app.state::<Self>().receivers.lock().remove(label);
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

fn plan_delivery(
    event: AttentionNotificationEvent,
    mode: &Notifications,
    windows: &[Window],
    native_capable: bool,
) -> Option<(Alert, Surface)> {
    let alert = Alert::from_event(event)?;
    let surface = select_surface(&alert, mode, windows, native_capable)?;
    Some((alert, surface))
}

impl Delivery {
    async fn show(
        &mut self,
        app: &AppHandle,
        receivers: &Receivers,
        surface: Surface,
        alert: Alert,
    ) {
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
                delivery_failed("Replace attention notification", &error);
                return;
            }
        }
        let shown = self
            .present(receivers, surface, &alert, async |alert| {
                os_notifications::send(app, alert.activation(), &alert.title, alert.body.as_deref())
                    .await
            })
            .await;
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

    async fn present(
        &mut self,
        receivers: &Receivers,
        surface: Surface,
        alert: &Alert,
        send_system: impl AsyncFnOnce(&Alert) -> Result<bool, String>,
    ) -> Result<Option<Shown>, String> {
        match surface {
            Surface::Toast(label, receiver) => {
                self.next_presentation += 1;
                let presentation = self.next_presentation.to_string();
                let delivered = receivers.send(
                    &label,
                    receiver,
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
            Surface::Native => Ok(send_system(alert).await?.then_some(Shown::Native)),
            Surface::Suppressed => Ok(None),
        }
    }

    async fn clear(
        &mut self,
        app: &AppHandle,
        receivers: &Receivers,
        id: &str,
    ) -> Result<(), String> {
        if let Some(record) = self.pending.get(id) {
            Self::dismiss(app, receivers, id, record.surface.as_ref()).await?;
            self.pending.remove(id);
        }
        Ok(())
    }

    async fn dismiss(
        app: &AppHandle,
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
                    label,
                    *receiver,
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
                match Self::dismiss(app, receivers, id, record.surface.as_ref()).await {
                    Ok(()) => record.surface = None,
                    Err(error) => delivery_failed("Retract attention for focused picker", &error),
                }
            }
        }
    }
}

#[derive(Serialize)]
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
    channel: Channel<WindowEvent>,
    picker: Option<Chat>,
) {
    let owner = window.state::<Owner>();
    owner
        .receivers
        .lock()
        .insert(window.label().to_owned(), Receiver { channel, picker });
    Owner::window_focused(window.app_handle().clone(), window.label().to_owned());
}

#[tauri::command]
pub(super) fn unregister_attention_receiver(window: tauri::WebviewWindow, key: ReceiverKey) {
    let owner = window.state::<Owner>();
    let mut receivers = owner.receivers.lock();
    if receivers
        .get(window.label())
        .is_some_and(|receiver| receiver.channel.id() == key)
    {
        receivers.remove(window.label());
    }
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
        .filter(|receiver| receiver.channel.id() == key)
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
        .is_some_and(|receiver| receiver.channel.id() == key)
    {
        return;
    }
    if persistent {
        let mut delivery = owner.delivery.lock().await;
        let Some(record) = delivery.pending.get_mut(&activation.id) else {
            return;
        };
        if !matches!(&record.surface, Some(Shown::Toast { receiver, presentation: current, .. })
            if *receiver == key && current == &presentation)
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

    #[derive(Debug, PartialEq)]
    enum DeliveryOutput {
        Native,
        Toast(&'static str),
    }

    async fn dispatch_turn(mode: Notifications, focused: Option<&str>) -> Vec<DeliveryOutput> {
        let event = AttentionNotificationEvent {
            sequence: 1,
            payload: Some(Payload::SessionTurnEnd(Box::new(SessionTurnEnd {
                session_id: "3cfd446e-3747-4073-a06c-17fe9e26f014".into(),
                project_id: "project".into(),
                assistant_content: "<div>Checks passed.</div>".into(),
                ..Default::default()
            }))),
            ..Default::default()
        };
        let output = std::sync::Arc::new(RegistryLock::new(Vec::new()));
        let receivers = Receivers::default();
        let windows = ["chat-a", "chat-b"].map(|label| {
            let events = output.clone();
            let channel = Channel::new(move |body| {
                let event: serde_json::Value = body.deserialize().unwrap();
                assert_eq!(event["alert"]["body"], "Checks passed.");
                events.lock().unwrap().push(DeliveryOutput::Toast(label));
                Ok(())
            });
            let receiver = Some(channel.id());
            receivers.lock().insert(
                label.into(),
                Receiver {
                    channel,
                    picker: None,
                },
            );
            Window {
                label: label.into(),
                focused: focused == Some(label),
                receiver,
                picker: None,
            }
        });
        let (alert, surface) = plan_delivery(event, &mode, &windows, true).unwrap();
        Delivery::default()
            .present(&receivers, surface, &alert, async |alert| {
                assert_eq!(alert.body.as_deref(), Some("Checks passed."));
                output.lock().unwrap().push(DeliveryOutput::Native);
                Ok(true)
            })
            .await
            .unwrap();
        drop(receivers);
        std::sync::Arc::into_inner(output)
            .unwrap()
            .into_inner()
            .unwrap()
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
