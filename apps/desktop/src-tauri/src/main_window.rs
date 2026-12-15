use std::{collections::HashMap, sync::Mutex};
use tauri::{Emitter, EventTarget, Manager};

use crate::AttentionNotificationActivation;

#[derive(Clone, serde::Serialize, serde::Deserialize)]
#[serde(tag = "kind")]
pub enum Destination {
    #[serde(rename = "home")]
    Home,
    #[serde(rename = "sessionChat", rename_all = "camelCase")]
    SessionChat {
        project_id: String,
        session_id: String,
    },
    #[serde(rename = "taskDetail", rename_all = "camelCase")]
    TaskDetail { task_id: String },
}

#[derive(Default)]
pub struct State {
    opening: Mutex<()>,
    navigation: Mutex<Delivery<Destination>>,
    notifications: Mutex<HashMap<String, Delivery<AttentionNotificationActivation>>>,
    startup_finished: Mutex<bool>,
}

impl State {
    pub fn closed(&self) {
        self.finish_startup();
        *self
            .navigation
            .lock()
            .expect("Main navigation state poisoned") = Delivery::default();
    }

    pub fn remove_notification_window(&self, label: &str) {
        self.notifications
            .lock()
            .expect("Notification delivery state poisoned")
            .remove(label);
    }

    pub fn loading(&self, label: &str) {
        let mut notifications = self
            .notifications
            .lock()
            .expect("Notification delivery state poisoned");
        if let Some(notification) = notifications.get_mut(label) {
            notification.ready = false;
        }
    }

    fn send_notification(
        &self,
        app: &tauri::AppHandle,
        label: &str,
        activation: AttentionNotificationActivation,
    ) -> Result<(), String> {
        self.notifications
            .lock()
            .map_err(|error| error.to_string())?
            .entry(label.to_owned())
            .or_default()
            .send(app, label, NOTIFICATION, activation)
    }

    pub fn initial_startup(&self) -> bool {
        !*self
            .startup_finished
            .lock()
            .expect("Startup state poisoned")
    }

    pub fn finish_startup(&self) {
        *self
            .startup_finished
            .lock()
            .expect("Startup state poisoned") = true;
    }

    pub fn connect<R: tauri::Runtime>(
        &self,
        app: &tauri::AppHandle<R>,
        owner: &crate::settings::SettingsOwner,
        launch: &crate::settings::DesktopLaunch,
        address: &str,
    ) -> Result<crate::settings::DesktopSettings, crate::settings::SettingsError> {
        let finished = self
            .startup_finished
            .lock()
            .expect("Startup state poisoned");
        if *finished {
            return Err(crate::settings::SettingsError::Storage(
                "Initial main-window startup has ended; restart to change servers.".into(),
            ));
        }
        owner.connect(
            app,
            launch,
            address,
            crate::settings::ConnectionMode::MainStartup,
        )
    }
}

#[tauri::command]
pub fn complete_main_startup(window: tauri::WebviewWindow, state: tauri::State<'_, State>) {
    if window.label() == "main" {
        state.finish_startup();
    }
}

struct Delivery<T> {
    ready: bool,
    pending: Option<T>,
}

impl<T> Default for Delivery<T> {
    fn default() -> Self {
        Self {
            ready: false,
            pending: None,
        }
    }
}

impl<T: Clone + serde::Serialize> Delivery<T> {
    fn send(
        &mut self,
        app: &tauri::AppHandle,
        label: &str,
        event: &str,
        value: T,
    ) -> Result<(), String> {
        if self.ready {
            app.emit_to(EventTarget::webview_window(label), event, value)
                .map_err(|error| error.to_string())
        } else {
            // Navigation is a destination, not a queue of work: the latest click wins.
            self.pending = Some(value);
            Ok(())
        }
    }

    fn set_ready(
        &mut self,
        app: &tauri::AppHandle,
        label: &str,
        event: &str,
        ready: bool,
    ) -> Result<(), String> {
        if !ready {
            self.ready = false;
            return Ok(());
        }
        if let Some(value) = &self.pending {
            app.emit_to(EventTarget::webview_window(label), event, value)
                .map_err(|error| error.to_string())?;
        }
        self.pending = None;
        self.ready = true;
        Ok(())
    }
}

const NAVIGATION: &str = "app://main-navigation";
const NOTIFICATION: &str = "app://attention-notification-activated";

pub fn create(app: &tauri::AppHandle) -> Result<tauri::WebviewWindow, String> {
    let config = app
        .config()
        .app
        .windows
        .iter()
        .find(|config| config.label == "main")
        .ok_or("Main window configuration is missing")?;
    let mut config = config.clone();
    config.transparent = app.state::<crate::settings::DesktopLaunch>().transparent();
    let window = tauri::WebviewWindowBuilder::from_config(app, &config)
        .map_err(|error| error.to_string())?
        .build()
        .map_err(|error| error.to_string())?;
    #[cfg(any(target_os = "macos", windows))]
    if config.transparent {
        let glass_window = window.clone();
        window
            .run_on_main_thread(move || {
                if let Err(error) = crate::native_glass::apply_to_window_now(&glass_window) {
                    eprintln!("Apply native window glass failed: {error}");
                }
            })
            .map_err(|error| error.to_string())?;
    }
    Ok(window)
}

fn show(window: &tauri::WebviewWindow) -> Result<(), String> {
    window.unminimize().map_err(|error| error.to_string())?;
    window.show().map_err(|error| error.to_string())?;
    window.set_focus().map_err(|error| error.to_string())
}

#[tauri::command]
pub async fn open_main_window(
    app: tauri::AppHandle,
    destination: Option<Destination>,
) -> Result<(), String> {
    open(&app, destination.map(Request::Navigation))
}

enum Request {
    Navigation(Destination),
    Notification(AttentionNotificationActivation),
}

fn open(app: &tauri::AppHandle, request: Option<Request>) -> Result<(), String> {
    let state = app.state::<State>();
    // Window creation dispatches to the UI thread. Its lifecycle callbacks must
    // remain free to reset delivery without waiting for creation to finish.
    let _opening = state.opening.lock().map_err(|error| error.to_string())?;
    let window = match app.get_webview_window("main") {
        Some(window) => window,
        None => create(app)?,
    };
    show(&window)?;
    match request {
        Some(Request::Navigation(destination)) => state
            .navigation
            .lock()
            .map_err(|error| error.to_string())?
            .send(app, window.label(), NAVIGATION, destination),
        Some(Request::Notification(activation)) => {
            state.send_notification(app, window.label(), activation)
        }
        None => Ok(()),
    }
}

#[derive(serde::Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum Channel {
    Navigation,
    Notification,
}

#[tauri::command]
pub async fn main_window_ready(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
    channel: Channel,
    ready: bool,
) -> Result<(), String> {
    let label = window.label();
    let state = app.state::<State>();
    match channel {
        Channel::Navigation if label == "main" => state
            .navigation
            .lock()
            .map_err(|error| error.to_string())?
            .set_ready(&app, label, NAVIGATION, ready),
        Channel::Navigation => Err("Only the main window can register navigation delivery".into()),
        Channel::Notification if ready => state
            .notifications
            .lock()
            .map_err(|error| error.to_string())?
            .entry(label.to_owned())
            .or_default()
            .set_ready(&app, label, NOTIFICATION, ready),
        Channel::Notification => {
            state.loading(label);
            Ok(())
        }
    }
}

pub fn activate(app: &tauri::AppHandle, activation: AttentionNotificationActivation) {
    #[cfg(target_os = "macos")]
    if let crate::AttentionNotificationTarget::SessionPrompt {
        window_label: Some(label),
        ..
    } = &activation.target
    {
        let label = label.clone();
        let handle = app.clone();
        if let Err(error) =
            app.run_on_main_thread(move || show_session_notification(&handle, &label, activation))
        {
            eprintln!("Open attention notification failed: {error}");
        }
        return;
    }
    activate_main(app, activation);
}

#[cfg(target_os = "macos")]
fn show_session_notification(
    app: &tauri::AppHandle,
    label: &str,
    activation: AttentionNotificationActivation,
) {
    let Some(window) = app.get_webview_window(label) else {
        activate_main(app, activation);
        return;
    };
    // Choose and show the live window on the UI thread, alongside its lifecycle events.
    let send = || {
        show(&window)?;
        app.state::<State>()
            .send_notification(app, window.label(), activation)
    };
    if let Err(error) = send() {
        eprintln!("Open attention notification failed: {error}");
    }
}

fn activate_main(app: &tauri::AppHandle, activation: AttentionNotificationActivation) {
    let app = app.clone();
    tauri::async_runtime::spawn(async move {
        if let Err(error) = open(&app, Some(Request::Notification(activation))) {
            eprintln!("Open attention notification failed: {error}");
        }
    });
}
