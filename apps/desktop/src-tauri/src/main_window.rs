use std::sync::Mutex;
use tauri::{Emitter, Manager};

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
    delivery: Mutex<MainWindow>,
    startup_finished: Mutex<bool>,
}

impl State {
    pub fn initial() -> Self {
        let mut delivery = MainWindow::default();
        if let Some(url) = initial_session_link() {
            delivery.navigation.pending = Some(Destination::Os(OsDestination::SessionLink { url }));
        }
        Self {
            delivery: Mutex::new(delivery),
            ..Self::default()
        }
    }

    pub fn closed(&self) {
        self.finish_startup();
        *self.delivery.lock().expect("Main window state poisoned") = MainWindow::default();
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

#[derive(Default)]
struct MainWindow {
    navigation: Delivery<Destination>,
    notification: Delivery<AttentionNotificationActivation>,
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
    fn send<R: tauri::Runtime>(
        &mut self,
        app: &tauri::AppHandle<R>,
        event: &str,
        value: T,
    ) -> Result<(), String> {
        if self.ready {
            app.emit_to("main", event, value)
                .map_err(|error| error.to_string())
        } else {
            // Navigation is a destination, not a queue of work: the latest click wins.
            self.pending = Some(value);
            Ok(())
        }
    }

    fn ready(&mut self, app: &tauri::AppHandle, event: &str) -> Result<(), String> {
        if let Some(value) = &self.pending {
            app.emit_to("main", event, value)
                .map_err(|error| error.to_string())?;
        }
        self.pending = None;
        self.ready = true;
        Ok(())
    }
}

const NAVIGATION: &str = "app://main-navigation";
const NOTIFICATION: &str = "app://attention-notification-activated";
const MIN_WINDOW_WIDTH: f64 = 320.0;
const MIN_WINDOW_HEIGHT: f64 = 213.0;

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

fn show<R: tauri::Runtime>(app: &tauri::AppHandle<R>) -> Result<(), String> {
    let window = match app.get_webview_window("main") {
        Some(window) => window,
        None => create(app)?,
    };
    show_window(&window)
}

fn show_window<R: tauri::Runtime>(window: &tauri::WebviewWindow<R>) -> Result<(), String> {
    #[cfg(target_os = "linux")]
    {
        use gtk::prelude::*;

        let shown_window = window.clone();
        let (sender, receiver) = std::sync::mpsc::sync_channel(1);
        window
            .run_on_main_thread(move || {
                let result = shown_window
                    .gtk_window()
                    .map(|native_window| {
                        // Popups start with hidden content and focus acceptance disabled.
                        native_window.set_accept_focus(true);
                        native_window.show_all();
                        native_window.present();
                    })
                    .map_err(|error| error.to_string());
                sender
                    .send(result)
                    .expect("native window presentation result receiver");
            })
            .map_err(|error| error.to_string())?;
        receiver.recv().map_err(|error| error.to_string())?
    }
    #[cfg(not(target_os = "linux"))]
    {
        window.unminimize().map_err(|error| error.to_string())?;
        window.show().map_err(|error| error.to_string())?;
        crate::attention::Owner::window_shown(window.app_handle());
        window.set_focus().map_err(|error| error.to_string())
    }
}

#[tauri::command]
pub fn show_native_dialog_window(app: tauri::AppHandle, label: String) -> Result<(), String> {
    let window = app
        .get_webview_window(&label)
        .ok_or_else(|| "Native dialog window is unavailable.".to_string())?;
    show_window(&window)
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
            .delivery
            .lock()
            .map_err(|error| error.to_string())?
            .navigation
            .send(app, NAVIGATION, destination);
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
        .last()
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
    show(app)?;
    let mut delivery = state.delivery.lock().map_err(|error| error.to_string())?;
    match request {
        Some(Request::Navigation(destination)) => {
            delivery.navigation.send(app, NAVIGATION, destination)
        }
        Some(Request::Notification(activation)) => {
            delivery.notification.send(app, NOTIFICATION, activation)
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
) -> Result<(), String> {
    if window.label() != "main" {
        return Err("Only the main window can register navigation delivery".into());
    }
    let state = app.state::<State>();
    let mut state = state.delivery.lock().map_err(|error| error.to_string())?;
    match channel {
        Channel::Navigation => state.navigation.ready(&app, NAVIGATION),
        Channel::Notification => state.notification.ready(&app, NOTIFICATION),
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
