use crate::attention_contract::kent::api::workflow_task::{
    attention_notification_event::Payload, AttentionNotificationEvent,
};
use crate::settings::{DesktopLaunch, Notifications, SettingsOwner};
use crate::{attention_stream, os_notifications, AttentionNotificationActivation};
#[cfg(not(test))]
use os_notifications::send as send_system;
use serde::Serialize;
use std::{collections::HashMap, sync::Mutex as RegistryLock, time::Duration};
use tauri::{AppHandle, Emitter, Manager};
#[cfg(test)]
use tests::send_system;
use tokio::sync::Mutex;

mod alert;
use alert::{id_key, Alert};
pub(super) use alert::{Chat, Target};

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
    #[cfg(target_os = "linux")]
    visibility_watchers: RegistryLock<HashMap<String, Vec<gtk::glib::SignalHandlerId>>>,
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

    fn windows<R: tauri::Runtime>(&self, app: &AppHandle<R>) -> Vec<Window> {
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

    fn invalidate<R: tauri::Runtime>(&self, app: &AppHandle<R>) {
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
        let windows = self.receivers.windows(app);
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
        let owner = app.state::<Self>();
        Self::remove_receiver(app, label, None);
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
        owner.report_failure(app);
    }

    pub(super) fn window_shown<R: tauri::Runtime>(app: &AppHandle<R>) {
        app.state::<Self>().report_failure(app);
    }

    pub(super) fn window_focus_gained(app: AppHandle, label: String) {
        app.state::<Self>().report_failure(&app);
        Self::window_focused(app, label);
    }

    #[cfg(target_os = "linux")]
    pub(super) fn watch_window_visibility<R: tauri::Runtime>(window: &tauri::Window<R>) {
        use gtk::{gdk::WindowState, prelude::*};

        let native_window = match window.gtk_window() {
            Ok(native_window) => native_window,
            Err(error) => {
                let cause = error.to_string();
                log("Watch native window visibility", &cause);
                debug_assert!(false, "Watch native window visibility: {cause}");
                return;
            }
        };
        let owner = window.state::<Self>();
        let mut watchers = owner
            .visibility_watchers
            .lock()
            .expect("Attention visibility watchers");
        // Page reloads reuse the same GTK window and must reuse its lifecycle callbacks.
        if watchers.contains_key(window.label()) {
            return;
        }

        // GTK processes Tauri's show request later; these signals report actual map and restore.
        let app = window.app_handle().clone();
        let focused_window = window.clone();
        let map_handler = native_window.connect_map(move |_| {
            Owner::window_shown(&app);
            report("Focus mapped native window", focused_window.set_focus());
        });

        let app = window.app_handle().clone();
        let focused_window = window.clone();
        let restore_handler = native_window.connect_window_state_event(move |_, event| {
            if event.changed_mask().contains(WindowState::ICONIFIED)
                && !event.new_window_state().contains(WindowState::ICONIFIED)
            {
                Owner::window_shown(&app);
                report("Focus restored native window", focused_window.set_focus());
            }
            gtk::glib::Propagation::Proceed
        });
        watchers.insert(
            window.label().to_owned(),
            vec![map_handler, restore_handler],
        );
    }

    #[cfg(target_os = "linux")]
    pub(super) fn window_destroyed<R: tauri::Runtime>(window: &tauri::Window<R>) {
        let owner = window.state::<Self>();
        let handlers = owner
            .visibility_watchers
            .lock()
            .expect("Attention visibility watchers")
            .remove(window.label());
        if let Some(handlers) = handlers {
            match window.gtk_window() {
                Ok(native_window) => {
                    for handler in handlers {
                        native_window.disconnect(handler);
                    }
                }
                Err(error) => {
                    let cause = error.to_string();
                    log("Unwatch native window visibility", &cause);
                    debug_assert!(false, "Unwatch native window visibility: {cause}");
                }
            }
        }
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
        persistent: bool,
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
    owner.report_failure(window.app_handle());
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

    pub(super) struct FocusedPopup(pub(super) Option<&'static str>);

    pub(super) async fn send_system<R: tauri::Runtime>(
        app: &AppHandle<R>,
        _activation: AttentionNotificationActivation,
        _title: &str,
        _body: Option<&str>,
    ) -> Result<bool, String> {
        app.state::<Output>()
            .0
            .lock()
            .unwrap()
            .push(DeliveryOutput::Native);
        Ok(true)
    }

    async fn dispatch_turn(
        mode: Notifications,
        focused: Option<&'static str>,
    ) -> Vec<DeliveryOutput> {
        let event = AttentionNotificationEvent {
            sequence: 1,
            payload: Some(Payload::SessionTurnEnd(Box::new(SessionTurnEnd {
                session_id: "3cfd446e-3747-4073-a06c-17fe9e26f014".into(),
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
                    picker: None,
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
