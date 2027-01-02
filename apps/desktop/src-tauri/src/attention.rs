use crate::attention_contract::kent::api::workflow_task::{
    attention_notification_event::Payload, AttentionNotificationEvent,
};
use crate::settings::{DesktopLaunch, Notifications, SettingsOwner};
use crate::{attention_stream, os_notifications, AttentionNotificationActivation};
#[cfg(not(test))]
use os_notifications::send as send_system;
use serde::Serialize;
use std::{
    collections::{HashMap, HashSet},
    sync::Mutex as RegistryLock,
    time::Duration,
};
use tauri::{AppHandle, Emitter, Manager};
#[cfg(test)]
use tests::send_system;
use tokio::sync::Mutex;

mod alert;
use alert::{id_key, Alert};
pub(super) use alert::{Chat, Target};

#[cfg(target_os = "linux")]
mod window_visibility;
#[cfg(target_os = "linux")]
pub(super) fn window_visibility_plugin() -> tauri::plugin::TauriPlugin<tauri::Wry> {
    window_visibility::plugin()
}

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

#[derive(Default)]
pub(super) struct Owner {
    observation: RegistryLock<Observation>,
    delivery: Mutex<Delivery>,
    receivers: Receivers,
}

#[derive(Default)]
enum Observation {
    #[default]
    NotStarted,
    Running(tauri::async_runtime::JoinHandle<()>),
    Stopped,
    Failed {
        failure: attention_stream::FailureReport,
        presented_in: Option<String>,
    },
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

#[derive(serde::Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct ChatDisplay {
    chat: Option<Chat>,
    picker_visible: bool,
}

struct Receiver {
    key: ReceiverKey,
    display: Option<ChatDisplay>,
}

impl Receiver {
    fn picker(&self) -> Option<&Chat> {
        self.display
            .as_ref()
            .filter(|display| display.picker_visible)?
            .chat
            .as_ref()
    }
}

type ReceiverKey = String;

#[derive(Default)]
struct ReceiverRegistry {
    active: HashMap<String, Receiver>,
    // A window can outlive its webview's listener. Once the route has been
    // reported, a reload gap must never revive the window's creation address.
    reported: HashSet<String>,
}

enum ReceiverRelease<'a> {
    Unregister(&'a str),
    Reload,
    Destroyed,
}

impl ReceiverRegistry {
    fn insert(&mut self, label: String, receiver: Receiver) -> Option<Receiver> {
        if receiver.display.is_some() {
            self.reported.insert(label.clone());
        }
        self.active.insert(label, receiver)
    }

    fn set_display(&mut self, label: &str, key: &str, display: ChatDisplay) -> bool {
        let Some(receiver) = self.active.get_mut(label).filter(|r| r.key == key) else {
            return false;
        };
        receiver.display = Some(display);
        self.reported.insert(label.to_owned());
        true
    }

    fn remove(&mut self, label: &str, reason: ReceiverRelease<'_>) -> Option<Receiver> {
        match reason {
            ReceiverRelease::Destroyed => {
                self.reported.remove(label);
            }
            ReceiverRelease::Unregister(key) if self.active.get(label)?.key != key => return None,
            ReceiverRelease::Unregister(_) | ReceiverRelease::Reload => {}
        }
        self.active.remove(label)
    }
}

#[derive(Default)]
struct Receivers(RegistryLock<ReceiverRegistry>);

impl Receivers {
    fn lock(&self) -> std::sync::MutexGuard<'_, ReceiverRegistry> {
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
            .active
            .get(label)
            .is_some_and(|receiver| receiver.key == key)
        {
            return Ok(false);
        }
        app.emit_to(tauri::EventTarget::webview_window(label), key, event)
            .map_err(|error| error.to_string())?;
        Ok(true)
    }

    fn windows<R: tauri::Runtime>(
        &self,
        app: &AppHandle<R>,
        suitable: impl Fn(&tauri::WebviewWindow<R>) -> bool,
    ) -> Vec<Window> {
        // Native getters may wait for the UI thread, so finish them before locking receivers.
        let windows = app
            .webview_windows()
            .into_iter()
            .filter_map(|(label, window)| {
                (visible(&window) && suitable(&window)).then(|| (label, focused(&window)))
            })
            .collect::<Vec<_>>();
        let receivers = self.lock();
        windows
            .into_iter()
            .map(|(label, focused)| {
                let receiver = receivers.active.get(&label);
                Window {
                    receiver: receiver.map(|value| value.key.clone()),
                    picker: receiver.and_then(Receiver::picker).cloned(),
                    label,
                    focused,
                }
            })
            .collect()
    }

    fn invalidate<R: tauri::Runtime>(&self, app: &AppHandle<R>) {
        let targets: Vec<_> = self
            .lock()
            .active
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
    Display {
        alert: Toast,
    },
    Dismiss {
        presentation: String,
    },
    Invalidate,
    Failed {
        failure: attention_stream::FailureReport,
    },
}

impl Owner {
    #[cfg(target_os = "macos")]
    pub(super) fn session_window<R: tauri::Runtime>(
        &self,
        app: &AppHandle<R>,
        session_id: &str,
    ) -> Option<tauri::WebviewWindow<R>> {
        // A New Chat keeps its original window label after delivery. Use the
        // live route even when there is no picker or the window is minimized.
        let dedicated = crate::main_window::native_chat_window_label(session_id);
        let mut windows = app.webview_windows();
        let receivers = self.receivers.lock();
        let display = |label: &str| receivers.active.get(label).and_then(|r| r.display.as_ref());
        let label = windows
            .keys()
            .filter(|label| label.as_str() != "main")
            .filter(|label| {
                display(label)
                    .and_then(|d| d.chat.as_ref())
                    .is_some_and(|chat| chat.session_id == session_id)
            })
            .min_by_key(|label| (*label != &dedicated, *label))
            // A dedicated Chat can receive a click before its first route report.
            .or_else(|| (!receivers.reported.contains(&dedicated)).then_some(&dedicated))?
            .clone();
        drop(receivers);
        windows.remove(&label)
    }

    pub(super) fn start(&self, app: &AppHandle) {
        let mut observation = self.observation.lock().expect("Attention observation");
        if matches!(*observation, Observation::NotStarted) {
            if let Err(error) = Self::spawn(app, &mut observation) {
                log("Could not start attention", error);
            }
        }
    }

    fn spawn(app: &AppHandle, observation: &mut Observation) -> Result<(), &'static str> {
        let launch = app.state::<DesktopLaunch>();
        let address = launch
            .active_address
            .lock()
            .expect("Desktop address lock")
            .clone()
            .ok_or("No active Desktop server address")?;
        let app = app.clone();
        *observation = Observation::Running(tauri::async_runtime::spawn(async move {
            let mut recovering = false;
            loop {
                let end = attention_stream::observe(
                    address.as_str(),
                    || recovering = true,
                    |event| {
                        let app = app.clone();
                        async move {
                            app.state::<Owner>().receive(&app, event).await;
                        }
                    },
                    |reason| log("Rejected attention frame", &reason.to_string()),
                )
                .await;
                let owner = app.state::<Owner>();
                if end.completed() {
                    *owner.observation.lock().expect("Attention observation") =
                        Observation::Stopped;
                    break;
                }
                let cause = end.to_string();
                log("Attention observation ended", &cause);
                owner.discard_inactive(&app).await;
                if !recovering || !end.transient() {
                    *owner.observation.lock().expect("Attention observation") =
                        Observation::Failed {
                            failure: end.failure(),
                            presented_in: None,
                        };
                    owner.report_failure(&app);
                    break;
                }
                tokio::time::sleep(RECONNECT_DELAY).await;
            }
        }));
        Ok(())
    }

    fn report_failure<R: tauri::Runtime>(&self, app: &AppHandle<R>) {
        let pending = matches!(
            *self.observation.lock().expect("Attention observation"),
            Observation::Failed {
                presented_in: None,
                ..
            }
        );
        if !pending {
            return;
        }
        let windows = self.receivers.windows(app, |window| !minimized(window));
        let Some(window) = toast_window(&windows) else {
            return;
        };
        let mut observation = self.observation.lock().expect("Attention observation");
        let Observation::Failed {
            failure,
            presented_in,
        } = &mut *observation
        else {
            return;
        };
        if presented_in.is_some() {
            return;
        }
        let key = window
            .receiver
            .as_deref()
            .expect("selected an attention receiver");
        match self.receivers.send(
            app,
            &window.label,
            key,
            WindowEvent::Failed {
                failure: failure.clone(),
            },
        ) {
            Ok(true) => *presented_in = Some(window.label.clone()),
            Ok(false) => {}
            Err(error) => log("Show attention failure", &error),
        }
    }

    async fn discard_inactive(&self, app: &AppHandle) {
        let mut delivery = self.delivery.lock().await;
        let receivers = self.receivers.lock();
        delivery.pending.retain(|id, record| match &record.surface {
            Some(Shown::Toast {
                label, receiver, ..
            }) => receivers
                .active
                .get(label)
                .is_some_and(|current| current.key == *receiver),
            Some(Shown::Native) => os_notifications::is_active(app, id),
            None => false,
        });
    }

    pub(super) fn stop(&self) {
        let mut observation = self.observation.lock().expect("Attention observation");
        if let Observation::Running(task) =
            std::mem::replace(&mut *observation, Observation::Stopped)
        {
            task.abort();
        }
    }

    async fn receive<R: tauri::Runtime>(
        &self,
        app: &AppHandle<R>,
        event: AttentionNotificationEvent,
    ) {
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
        let windows = self.receivers.windows(app, |_| true);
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
        Self::window_unavailable(app, label, ReceiverRelease::Destroyed);
    }

    fn window_unavailable(app: &AppHandle, label: &str, reason: ReceiverRelease<'_>) {
        let owner = app.state::<Self>();
        Self::remove_receiver(app, label, reason);
        {
            let mut observation = owner.observation.lock().expect("Attention observation");
            match &mut *observation {
                Observation::Failed { presented_in, .. }
                    if presented_in.as_deref() == Some(label) =>
                {
                    *presented_in = None;
                }
                _ => {}
            }
        }
        Self::window_shown(app);
    }

    pub(super) fn window_shown<R: tauri::Runtime>(app: &AppHandle<R>) {
        let app = app.clone();
        tauri::async_runtime::spawn(async move {
            app.state::<Self>().report_failure(&app);
        });
    }

    pub(super) fn window_focus_gained(app: AppHandle, label: String) {
        Self::window_shown(&app);
        Self::window_focused(app, label);
    }

    pub(super) fn window_loading(app: &AppHandle, label: &str) {
        Self::window_unavailable(app, label, ReceiverRelease::Reload);
    }

    fn remove_receiver(app: &AppHandle, label: &str, reason: ReceiverRelease<'_>) {
        let removed = app.state::<Self>().receivers.lock().remove(label, reason);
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

#[tauri::command]
pub(super) fn retry_attention_observation(app: AppHandle) -> Result<(), &'static str> {
    let owner = app.state::<Owner>();
    let mut observation = owner.observation.lock().expect("Attention observation");
    if matches!(*observation, Observation::Failed { .. }) {
        Owner::spawn(&app, &mut observation)?;
    }
    Ok(())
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
        let persistent = alert.revision.is_some()
            || (*mode == Notifications::Automatic
                && matches!(&surface, Surface::Toast(label, _) if windows.iter().any(|window| window.focused && &window.label == label)));
        let shown = self
            .present(app, receivers, surface, &alert, persistent)
            .await;
        let surface = shown.unwrap_or_else(|error| {
            delivery_failed("Deliver attention notification", &error);
            None
        });
        if let Some(revision) = alert.revision {
            let prompt = match alert.target {
                Target::SessionPrompt { chat, .. } => Some(chat),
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
        persistent: bool,
    ) -> Result<Option<Shown>, String> {
        let activation = alert.activation(&surface);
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
                            activation,
                            presentation: presentation.clone(),
                            persistent,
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
                    send_system(app, activation, &alert.title, alert.body.as_deref())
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
            Self::dismiss(
                app,
                receivers,
                id,
                record.surface.as_ref(),
                os_notifications::Dismissal::Withdrawn,
            )
            .await?;
        }
        Ok(())
    }

    async fn dismiss<R: tauri::Runtime>(
        app: &AppHandle<R>,
        receivers: &Receivers,
        id: &str,
        surface: Option<&Shown>,
        reason: os_notifications::Dismissal,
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
            Some(Shown::Native) => os_notifications::dismiss(app, id, reason).await,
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
            .active
            .get(label)
            .and_then(Receiver::picker)
            .cloned();
        let Some(chat) = picker else { return };
        let Some(window) = app.get_webview_window(label) else {
            return;
        };
        if !visible(&window) || !focused(&window) || mode(app) != Some(Notifications::Automatic) {
            return;
        }
        for (id, record) in &mut self.pending {
            if record.prompt.as_ref() == Some(&chat) {
                if let Err(error) = Self::dismiss(
                    app,
                    receivers,
                    id,
                    record.surface.take().as_ref(),
                    os_notifications::Dismissal::FocusChanged,
                )
                .await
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
    display: Option<ChatDisplay>,
) {
    let owner = window.state::<Owner>();
    let previous = owner
        .receivers
        .lock()
        .insert(window.label().to_owned(), Receiver { key, display });
    if let Some(previous) = previous {
        Owner::retire_presentations(window.app_handle(), previous.key);
    }
    Owner::window_shown(window.app_handle());
    Owner::window_focused(window.app_handle().clone(), window.label().to_owned());
}

#[tauri::command]
pub(super) fn unregister_attention_receiver(window: tauri::WebviewWindow, key: ReceiverKey) {
    Owner::remove_receiver(
        window.app_handle(),
        window.label(),
        ReceiverRelease::Unregister(&key),
    );
}

#[tauri::command]
pub(super) fn attention_chat_display(
    window: tauri::WebviewWindow,
    key: ReceiverKey,
    display: ChatDisplay,
) {
    let owner = window.state::<Owner>();
    if !owner
        .receivers
        .lock()
        .set_display(window.label(), &key, display)
    {
        return;
    }
    Owner::window_focused(window.app_handle().clone(), window.label().to_owned());
}

#[tauri::command]
pub(super) async fn attention_toast_closed(
    window: tauri::WebviewWindow,
    activation: AttentionNotificationActivation,
    key: ReceiverKey,
    presentation: String,
    clicked: bool,
) {
    let owner = window.state::<Owner>();
    if !owner
        .receivers
        .lock()
        .active
        .get(window.label())
        .is_some_and(|receiver| receiver.key == key)
    {
        return;
    }
    {
        let mut delivery = owner.delivery.lock().await;
        if let Some(record) = delivery.pending.get_mut(&activation.id) {
            if matches!(&record.surface, Some(Shown::Toast { receiver, presentation: current, .. })
                if receiver == &key && current == &presentation)
            {
                record.surface = None;
            }
        }
    }
    if clicked {
        crate::main_window::activate(window.app_handle(), activation);
    }
}

fn mode<R: tauri::Runtime>(app: &AppHandle<R>) -> Option<Notifications> {
    app.state::<SettingsOwner>()
        .read(app)
        .map(|settings| settings.notifications)
        .map_err(|error| log("Read attention settings", &format!("{error:?}")))
        .ok()
}

fn visible<R: tauri::Runtime>(window: &tauri::WebviewWindow<R>) -> bool {
    window.is_visible().unwrap_or_else(|error| {
        log("Read attention window visibility", &error.to_string());
        false
    })
}

fn focused<R: tauri::Runtime>(window: &tauri::WebviewWindow<R>) -> bool {
    #[cfg(test)]
    if let Some(input) = window.try_state::<tests::FocusedPopup>() {
        return input.0 == Some(window.label());
    }
    window.is_focused().unwrap_or_else(|error| {
        log("Read attention window focus", &error.to_string());
        false
    })
}

fn minimized<R: tauri::Runtime>(window: &tauri::WebviewWindow<R>) -> bool {
    window.is_minimized().unwrap_or_else(|error| {
        log("Read attention window minimized state", &error.to_string());
        true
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
        attention::SessionTurnEnd,
        workflow_task::{
            self as at, attention_notification::State, attention_notification_event::Payload,
            AttentionNotificationKind as Kind,
        },
    };
    use tauri::Listener;

    const SESSION: &str = "3cfd446e-3747-4073-a06c-17fe9e26f014";

    fn prompt(
        session: &str,
        tool_call: &str,
        kind: Kind,
        state: State,
    ) -> AttentionNotificationEvent {
        let pending = at::AttentionNotification {
            id: at::AttentionNotificationID {
                kind: kind.into(),
                value: Some(at::attention_notification_id::Value::Uuid(tool_call.into())),
                ..Default::default()
            }
            .into(),
            revision: 1,
            state: Some(state),
            target: at::AttentionNotificationTarget {
                target: at::SessionPromptAttentionTarget {
                    session_id: session.into(),
                    project_id: "project".into(),
                    ..Default::default()
                }
                .into(),
                ..Default::default()
            }
            .into(),
            ..Default::default()
        };
        AttentionNotificationEvent {
            sequence: 1,
            payload: pending.into(),
            ..Default::default()
        }
    }

    #[test]
    fn only_macos_system_activations_address_the_session_prompt() {
        for (kind, state) in [
            (Kind::Question, State::Question(Default::default())),
            (Kind::Approval, State::Approval(Default::default())),
        ] {
            let alert = Alert::from_event(prompt(SESSION, "tool-call-1", kind, state)).unwrap();
            let native = serde_json::to_value(alert.activation(&Surface::Native)).unwrap();
            let toast = serde_json::to_value(
                alert.activation(&Surface::Toast("main".into(), "receiver".into())),
            )
            .unwrap();
            assert!(toast["target"].get("action").is_none());
            let clicked: AttentionNotificationActivation =
                serde_json::from_value(toast.clone()).unwrap();
            assert_eq!(serde_json::to_value(clicked).unwrap(), toast);
            if cfg!(target_os = "macos") {
                assert_eq!(
                    native["target"]["action"],
                    serde_json::json!({"kind":"focus_prompt","toolCallID":"tool-call-1"})
                );
            } else {
                assert_eq!(native, toast);
            }
        }
    }

    #[test]
    fn batch_click_carries_the_batch_id_without_a_tool_call_action() {
        let uuid = "123e4567-e89b-42d3-a456-426614174009";
        let mut event = prompt(
            SESSION,
            uuid,
            Kind::SessionQuestionBatch,
            State::Question(Box::new(
                crate::attention_contract::kent::api::attention::QuestionState {
                    display_count: 2,
                    ..Default::default()
                },
            )),
        );
        let Some(Payload::Pending(pending)) = &mut event.payload else {
            panic!("Expected a pending question");
        };
        pending.id.as_option_mut().unwrap().value =
            Some(at::attention_notification_id::Value::BatchUuid(uuid.into()));
        let alert = Alert::from_event(event).unwrap();
        let native = serde_json::to_value(alert.activation(&Surface::Native)).unwrap();
        assert_eq!(native["questionBatchNotificationID"], uuid);
        assert!(native["target"].get("action").is_none());
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn mac_session_click_follows_a_new_chat_window_across_delivery_and_navigation() {
        let app = tauri::test::mock_app();
        let owner = Owner::default();
        let new_chat = "native-dialog-new-chat-123";
        let dedicated = crate::main_window::native_chat_window_label("old");
        for label in ["main", new_chat, &dedicated] {
            tauri::WebviewWindowBuilder::new(&app, label, Default::default())
                .build()
                .unwrap();
        }
        let show = |label: &str, session: Option<&str>, picker: bool| {
            let display: ChatDisplay = serde_json::from_value(serde_json::json!({
                "chat": session.map(|id| serde_json::json!({"projectID": "project", "sessionID": id})),
                "pickerVisible": picker,
            })).unwrap();
            owner.receivers.lock().insert(
                label.to_owned(),
                Receiver {
                    key: label.to_owned(),
                    display: Some(display),
                },
            );
        };
        let destination = |session| {
            owner
                .session_window(app.handle(), session)
                .map(|w| w.label().to_owned())
        };
        show("main", Some(SESSION), true);
        show(new_chat, None, false);
        assert_eq!(destination(SESSION), None);
        show(new_chat, Some(SESSION), false);
        assert_eq!(destination(SESSION).as_deref(), Some(new_chat));
        assert!(owner.receivers.lock().active[new_chat].picker().is_none());

        show(new_chat, Some("next"), true);
        assert_eq!(destination(SESSION), None);
        assert_eq!(destination("next").as_deref(), Some(new_chat));
        show(new_chat, None, false);
        assert_eq!(destination("next"), None);

        // A dedicated label is usable during startup, until the window reports its route.
        assert_eq!(destination("old").as_deref(), Some(dedicated.as_str()));
        show(&dedicated, Some("other"), false);
        assert_eq!(destination("old"), None);
        assert_eq!(destination("other").as_deref(), Some(dedicated.as_str()));

        // Reload removes the listener while the window retains its creation label.
        owner
            .receivers
            .lock()
            .remove(&dedicated, ReceiverRelease::Reload);
        assert_eq!(destination("old"), None);
        owner.receivers.lock().insert(
            dedicated.clone(),
            Receiver {
                key: "next".into(),
                display: None,
            },
        );
        assert_eq!(destination("old"), None);
        let display = || ChatDisplay {
            chat: None,
            picker_visible: false,
        };
        assert!(!owner
            .receivers
            .lock()
            .set_display(&dedicated, "stale", display()));
        assert!(owner
            .receivers
            .lock()
            .set_display(&dedicated, "next", display()));
        owner
            .receivers
            .lock()
            .remove(&dedicated, ReceiverRelease::Unregister("next"));
        assert_eq!(destination("old"), None);

        // A newly created window with a reused label starts with a fresh route.
        owner
            .receivers
            .lock()
            .remove(&dedicated, ReceiverRelease::Destroyed);
        assert_eq!(destination("old").as_deref(), Some(dedicated.as_str()));
        show("closed", Some(SESSION), false);
        assert_eq!(destination(SESSION), None);
    }

    #[test]
    fn automatic_only_suppresses_prompts_for_the_focused_picker() {
        let window = Window {
            label: "chat".into(),
            focused: true,
            receiver: Some("receiver".into()),
            picker: Some(
                serde_json::from_value(serde_json::json!({
                    "projectID": "project", "sessionID": SESSION
                }))
                .unwrap(),
            ),
        };
        let question = |session| {
            Alert::from_event(prompt(
                session,
                "call",
                Kind::Question,
                State::Question(Default::default()),
            ))
            .unwrap()
        };
        let selected = |alert: &Alert, mode| {
            select_surface(alert, &mode, std::slice::from_ref(&window), true).unwrap()
        };
        let matching = question(SESSION);
        assert_eq!(
            selected(&matching, Notifications::Automatic),
            Surface::Suppressed
        );
        assert_eq!(
            selected(
                &question("8d82a12c-4289-40d0-be82-1b9b21771ee5"),
                Notifications::Automatic
            ),
            Surface::Toast("chat".into(), "receiver".into())
        );
        assert_eq!(selected(&matching, Notifications::Native), Surface::Native);
        assert_eq!(
            selected(&matching, Notifications::InApp),
            Surface::Toast("chat".into(), "receiver".into())
        );
    }

    #[derive(Debug, PartialEq)]
    enum DeliveryOutput {
        Native(serde_json::Value),
        Toast(&'static str),
    }

    #[derive(Default)]
    struct Output(RegistryLock<Vec<DeliveryOutput>>);

    pub(super) struct FocusedPopup(pub(super) Option<&'static str>);

    pub(super) async fn send_system<R: tauri::Runtime>(
        app: &AppHandle<R>,
        activation: AttentionNotificationActivation,
        _title: &str,
        _body: Option<&str>,
    ) -> Result<bool, String> {
        app.state::<Output>()
            .0
            .lock()
            .unwrap()
            .push(DeliveryOutput::Native(
                serde_json::to_value(activation.target).unwrap(),
            ));
        Ok(true)
    }

    async fn dispatch_turn(
        mode: Notifications,
        focused: Option<&'static str>,
    ) -> Vec<DeliveryOutput> {
        let event = AttentionNotificationEvent {
            sequence: 1,
            payload: Some(Payload::SessionTurnEnd(Box::new(SessionTurnEnd {
                session_id: SESSION.into(),
                project_id: "project".into(),
                assistant_content: "Checks passed.".into(),
                ..Default::default()
            }))),
            ..Default::default()
        };
        let dir = tempfile::tempdir().unwrap();
        let app = tauri::test::mock_builder()
            .plugin(tauri_plugin_store::Builder::new().build())
            .build(tauri::test::mock_context(tauri::test::noop_assets()))
            .unwrap();
        app.manage(Output::default());
        app.manage(FocusedPopup(focused));
        let settings = SettingsOwner::new(dir.path().join("settings.json"));
        settings
            .change(
                app.handle(),
                crate::settings::SettingsChange::Notifications(mode),
            )
            .unwrap();
        app.manage(settings);
        let owner = Owner::default();
        for label in ["chat-a", "chat-b"] {
            let popup = tauri::WebviewWindowBuilder::new(&app, label, tauri::WebviewUrl::default())
                .build()
                .unwrap();
            let key = format!("attention-test-{label}");
            let handle = app.handle().clone();
            popup.listen(&key, move |_| {
                handle
                    .state::<Output>()
                    .0
                    .lock()
                    .unwrap()
                    .push(DeliveryOutput::Toast(label));
            });
            owner.receivers.lock().insert(
                label.into(),
                Receiver {
                    key: key.clone(),
                    display: None,
                },
            );
        }
        owner.receive(app.handle(), event).await;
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
            [turn_notification()]
        );
    }

    #[tokio::test]
    async fn native_delivers_once_to_the_os_even_with_a_focused_popup() {
        assert_eq!(
            dispatch_turn(Notifications::Native, Some("chat-b")).await,
            [turn_notification()]
        );
    }

    fn turn_notification() -> DeliveryOutput {
        let mut target = serde_json::json!({
            "kind": "session_prompt", "projectID": "project", "sessionID": SESSION
        });
        if cfg!(target_os = "macos") {
            target["action"] = serde_json::json!({"kind": "latest"});
        }
        DeliveryOutput::Native(target)
    }
}
