use std::{
    collections::{HashMap, HashSet},
    sync::Mutex,
};
use tauri::{Emitter, EventTarget, Manager};

use crate::AttentionNotificationActivation;

#[derive(Clone, serde::Serialize)]
#[serde(untagged)]
enum Destination {
    Ordinary(OrdinaryDestination),
    Os(OsDestination),
}

#[derive(Clone, serde::Serialize, serde::Deserialize)]
#[serde(tag = "kind")]
pub enum OrdinaryDestination {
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

#[derive(Clone, serde::Serialize, serde::Deserialize)]
#[serde(tag = "kind")]
pub(crate) enum OsDestination {
    #[serde(rename = "sessionLink", rename_all = "camelCase")]
    SessionLink { url: String },
    #[serde(rename = "workflowFile")]
    WorkflowFile { path: String },
}

#[derive(Default)]
pub struct State {
    opening: Mutex<()>,
    navigation: Mutex<Delivery<Destination>>,
    notifications: Mutex<HashMap<String, Delivery<AttentionNotificationActivation>>>,
    startup_finished: Mutex<bool>,
}

impl State {
    pub fn initial() -> Self {
        Self {
            navigation: Mutex::new(Delivery {
                pending: initial_session_link()
                    .map(|url| Destination::Os(OsDestination::SessionLink { url })),
                ..Delivery::default()
            }),
            ..Self::default()
        }
    }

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
            notification.listeners.clear();
        }
    }

    fn send_notification<R: tauri::Runtime>(
        &self,
        app: &tauri::AppHandle<R>,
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

    fn set_ready<R: tauri::Runtime>(
        &self,
        app: &tauri::AppHandle<R>,
        label: &str,
        channel: Channel,
        ready: bool,
    ) -> Result<(), String> {
        match channel {
            Channel::Navigation if label == "main" => self
                .navigation
                .lock()
                .map_err(|error| error.to_string())?
                .set_ready(app, label, channel, ready),
            Channel::Navigation => {
                Err("Only the main window can register navigation delivery".into())
            }
            Channel::Notification(_) => {
                let mut windows = self
                    .notifications
                    .lock()
                    .map_err(|error| error.to_string())?;
                let delivery = if ready {
                    windows.entry(label.to_owned()).or_default()
                } else if let Some(delivery) = windows.get_mut(label) {
                    delivery
                } else {
                    // A late release must not recreate a destroyed window.
                    return Ok(());
                };
                delivery.set_ready(app, label, channel, ready)
            }
        }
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
        window
            .state::<crate::attention::Owner>()
            .start(window.app_handle());
    }
}

struct Delivery<T> {
    // During a route transition two activation scopes can overlap in one window.
    listeners: HashSet<Channel>,
    pending: Option<T>,
}

impl<T> Default for Delivery<T> {
    fn default() -> Self {
        Self {
            listeners: HashSet::new(),
            pending: None,
        }
    }
}

impl<T: Clone + serde::Serialize> Delivery<T> {
    fn send<R: tauri::Runtime>(
        &mut self,
        app: &tauri::AppHandle<R>,
        label: &str,
        event: &str,
        value: T,
    ) -> Result<(), String> {
        if !self.listeners.is_empty() {
            app.emit_to(EventTarget::webview_window(label), event, value)
                .map_err(|error| error.to_string())
        } else {
            // Navigation is a destination, not a queue of work: the latest click wins.
            self.pending = Some(value);
            Ok(())
        }
    }

    fn set_ready<R: tauri::Runtime>(
        &mut self,
        app: &tauri::AppHandle<R>,
        label: &str,
        channel: Channel,
        ready: bool,
    ) -> Result<(), String> {
        if !ready {
            self.listeners.remove(&channel);
            return Ok(());
        }
        if let Some(value) = &self.pending {
            let event = match channel {
                Channel::Navigation => NAVIGATION,
                Channel::Notification(_) => NOTIFICATION,
            };
            app.emit_to(EventTarget::webview_window(label), event, value)
                .map_err(|error| error.to_string())?;
        }
        self.pending = None;
        self.listeners.insert(channel);
        Ok(())
    }
}

const NAVIGATION: &str = "app://main-navigation";
const NOTIFICATION: &str = "app://attention-notification-activated";
const MIN_WINDOW_WIDTH: f64 = 320.0;
const MIN_WINDOW_HEIGHT: f64 = 213.0;

#[tauri::command]
pub fn native_chat_window_label(session_id: &str) -> String {
    format!("native-dialog-chat-{session_id}")
}

#[derive(serde::Serialize)]
#[serde(rename_all = "camelCase")]
pub struct DialogWindowDefaults {
    min_width: f64,
    min_height: f64,
    transparent: bool,
}

#[tauri::command]
pub fn dialog_window_defaults(
    launch: tauri::State<'_, crate::settings::DesktopLaunch>,
) -> DialogWindowDefaults {
    DialogWindowDefaults {
        min_width: MIN_WINDOW_WIDTH,
        min_height: MIN_WINDOW_HEIGHT,
        transparent: launch.transparent(),
    }
}

pub fn create<R: tauri::Runtime>(
    app: &tauri::AppHandle<R>,
) -> Result<tauri::WebviewWindow<R>, String> {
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
        .min_inner_size(MIN_WINDOW_WIDTH, MIN_WINDOW_HEIGHT)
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

fn show<R: tauri::Runtime>(window: &tauri::WebviewWindow<R>) -> Result<(), String> {
    window.unminimize().map_err(|error| error.to_string())?;
    window.show().map_err(|error| error.to_string())?;
    #[cfg(not(target_os = "linux"))]
    crate::attention::Owner::window_shown(window.app_handle());
    window.set_focus().map_err(|error| error.to_string())
}

#[cfg(not(target_os = "linux"))]
#[tauri::command]
pub fn show_native_dialog_window(app: tauri::AppHandle, label: String) -> Result<(), String> {
    let window = app
        .get_webview_window(&label)
        .ok_or_else(|| "Native dialog window is unavailable.".to_string())?;
    show(&window)
}

#[tauri::command]
pub async fn open_main_window(
    app: tauri::AppHandle,
    destination: Option<OrdinaryDestination>,
) -> Result<(), String> {
    open(
        &app,
        destination
            .map(Destination::Ordinary)
            .map(Request::Navigation),
    )
}

pub fn open_initial(app: &tauri::AppHandle) -> Result<(), String> {
    open(app, None)
}

pub(crate) fn activate_from_os(
    app: &tauri::AppHandle,
    destination: Option<OsDestination>,
) -> Result<(), String> {
    let request = destination.map(Destination::Os).map(Request::Navigation);
    let state = app.state::<State>();
    // A forwarded opener must not block initial UI-thread window creation.
    if state.initial_startup() && app.get_webview_window("main").is_none() {
        let Some(Request::Navigation(destination)) = request else {
            return Ok(());
        };
        return state
            .navigation
            .lock()
            .map_err(|error| error.to_string())?
            .send(app, "main", NAVIGATION, destination);
    }
    let app = app.clone();
    tauri::async_runtime::spawn(async move {
        if let Err(error) = open(&app, request) {
            eprintln!("Open main window from OS activation failed: {error}");
        }
    });
    Ok(())
}

#[cfg(any(target_os = "linux", target_os = "windows"))]
fn session_link_argument(arguments: impl IntoIterator<Item = String>) -> Option<String> {
    arguments
        .into_iter()
        .filter(|argument| {
            argument
                .split_once(':')
                .map(|(scheme, _)| scheme.eq_ignore_ascii_case("kent"))
                .unwrap_or(false)
        })
        .last()
}

fn initial_session_link() -> Option<String> {
    #[cfg(any(target_os = "linux", target_os = "windows"))]
    {
        session_link_argument(std::env::args().skip(1))
    }
    #[cfg(not(any(target_os = "linux", target_os = "windows")))]
    {
        None
    }
}

#[cfg(any(target_os = "linux", target_os = "windows"))]
fn activate_from_arguments(app: &tauri::AppHandle, arguments: Vec<String>) {
    let destination = session_link_argument(arguments.into_iter().skip(1))
        .map(|url| OsDestination::SessionLink { url });
    if let Err(error) = activate_from_os(app, destination) {
        eprintln!("Open main window from second launch failed: {error}");
    }
}

#[cfg(any(target_os = "linux", target_os = "windows"))]
pub fn install_single_instance_plugin(
    builder: tauri::Builder<tauri::Wry>,
) -> tauri::Builder<tauri::Wry> {
    builder.plugin(tauri_plugin_single_instance::init(|app, args, _cwd| {
        activate_from_arguments(app, args)
    }))
}

#[cfg(target_os = "macos")]
pub fn open_mac_session_link(app: &tauri::AppHandle, urls: Vec<tauri::Url>) {
    let Some(url) = urls
        .into_iter()
        .filter(|url| url.scheme() == "kent")
        .map(|url| url.to_string())
        .next_back()
    else {
        return;
    };
    if let Err(error) = activate_from_os(app, Some(OsDestination::SessionLink { url })) {
        eprintln!("Open Session link from macOS failed: {error}");
    }
}

enum Request {
    Navigation(Destination),
    Notification(AttentionNotificationActivation),
}

fn open<R: tauri::Runtime>(
    app: &tauri::AppHandle<R>,
    request: Option<Request>,
) -> Result<(), String> {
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

#[derive(serde::Deserialize, PartialEq, Eq, Hash)]
#[serde(rename_all = "camelCase")]
pub enum Channel {
    Navigation,
    Notification(String),
}

#[tauri::command]
pub async fn main_window_ready(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
    channel: Channel,
    ready: bool,
) -> Result<(), String> {
    app.state::<State>()
        .set_ready(&app, window.label(), channel, ready)
}

#[cfg(target_os = "macos")]
pub fn activate_system<R: tauri::Runtime>(
    app: &tauri::AppHandle<R>,
    activation: AttentionNotificationActivation,
) {
    if let crate::attention::Target::SessionPrompt { chat, .. } = &activation.target {
        let session_id = chat.session_id.clone();
        let handle = app.clone();
        if let Err(error) = app
            .run_on_main_thread(move || show_session_notification(&handle, &session_id, activation))
        {
            eprintln!("Open attention notification failed: {error}");
        }
        return;
    }
    activate(app, activation);
}

#[cfg(target_os = "macos")]
fn show_session_notification<R: tauri::Runtime>(
    app: &tauri::AppHandle<R>,
    session_id: &str,
    activation: AttentionNotificationActivation,
) {
    let Some(window) = app
        .state::<crate::attention::Owner>()
        .session_window(app, session_id)
    else {
        activate(app, activation);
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

pub fn activate<R: tauri::Runtime>(
    app: &tauri::AppHandle<R>,
    activation: AttentionNotificationActivation,
) {
    let app = app.clone();
    tauri::async_runtime::spawn(async move {
        if let Err(error) = open(&app, Some(Request::Notification(activation))) {
            eprintln!("Open attention notification failed: {error}");
        }
    });
}

#[cfg(all(test, target_os = "macos"))]
mod tests {
    use super::*;
    use crate::attention::{Chat, Target};
    use std::{sync::mpsc, time::Duration};
    use tauri::Listener;

    #[test]
    fn mac_system_click_targets_the_live_chat_window_and_other_clicks_use_main() {
        let app = tauri::test::mock_app();
        app.manage(State::default());
        app.manage(crate::attention::Owner::default());
        let state = app.state::<State>();
        let (sender, received) = mpsc::channel();
        let popup = native_chat_window_label("session");
        for label in ["main", popup.as_str()] {
            let window = tauri::WebviewWindowBuilder::new(&app, label, Default::default())
                .build()
                .unwrap();
            let sender = sender.clone();
            let source = label.to_owned();
            window.listen(NOTIFICATION, move |event| {
                let payload: serde_json::Value = serde_json::from_str(event.payload()).unwrap();
                sender.send((source.clone(), payload)).unwrap();
            });
        }
        let activation = |session: &str| {
            let chat: Chat = serde_json::from_value(serde_json::json!({
                "projectID": "project", "sessionID": session
            }))
            .unwrap();
            AttentionNotificationActivation {
                id: session.into(),
                target: Target::latest(chat),
                question_batch_notification_id: None,
            }
        };
        let next = || received.recv_timeout(Duration::from_secs(2)).unwrap();
        let set_ready = |label: &str, key: &str, ready| {
            let channel: Channel =
                serde_json::from_value(serde_json::json!({"notification": key})).unwrap();
            state
                .set_ready(app.handle(), label, channel, ready)
                .unwrap();
        };
        set_ready("main", "main-listener", true);
        activate_system(app.handle(), activation("session"));
        assert!(received.try_recv().is_err());
        set_ready(&popup, "first", true);
        let (label, event) = next();
        assert_eq!(label, popup);
        assert_eq!(event["target"]["action"]["kind"], "latest");

        // A new receiver becomes ready before the previous stream finishes closing.
        set_ready(&popup, "next", true);
        set_ready(&popup, "first", false);
        activate_system(app.handle(), activation("session"));
        assert_eq!(next().0, popup);

        // A reload invalidates all listeners. A delayed cleanup from the old
        // page must not withdraw readiness from the newly registered page.
        state.loading(&popup);
        activate_system(app.handle(), activation("session"));
        assert!(received.try_recv().is_err());
        set_ready(&popup, "after-reload", true);
        assert_eq!(next().0, popup);
        set_ready(&popup, "next", false);
        activate_system(app.handle(), activation("session"));
        assert_eq!(next().0, popup);

        activate_system(app.handle(), activation("another-session"));
        let (label, event) = next();
        assert_eq!(label, "main");
        assert_eq!(event["target"]["sessionID"], "another-session");
        activate(app.handle(), activation("session"));
        let (label, event) = next();
        assert_eq!(label, "main");
        assert_eq!(event["target"]["sessionID"], "session");
    }
}
