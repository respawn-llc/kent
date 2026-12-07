use tauri::{
    utils::config::BackgroundThrottlingPolicy, AppHandle, Manager, Runtime, State, WebviewUrl,
    WebviewWindow, WebviewWindowBuilder,
};

use crate::settings::{DesktopLaunch, ServerAddress};

pub const OBSERVER_LABEL: &str = "dock-badge-observer";
const OBSERVER_URL: &str = "index.html?dockBadgeObserver";

pub fn create<R: Runtime>(app: &AppHandle<R>) -> Result<WebviewWindow<R>, String> {
    WebviewWindowBuilder::new(app, OBSERVER_LABEL, WebviewUrl::App(OBSERVER_URL.into()))
        .title("Kent")
        .visible(false)
        .focused(false)
        .focusable(false)
        .decorations(false)
        .resizable(false)
        .skip_taskbar(true)
        .background_throttling(BackgroundThrottlingPolicy::Disabled)
        .build()
        .map_err(|error| format!("Create Dock badge observer failed: {error}"))
}

/// Clears the badge without showing a literal zero. A missing observer is not
/// an error: on initial startup there is nothing to clear. Called while the
/// active-address lock is held by the selection owner.
pub fn clear<R: Runtime>(app: &AppHandle<R>) -> Result<(), String> {
    let Some(observer) = app.get_webview_window(OBSERVER_LABEL) else {
        return Ok(());
    };
    observer
        .set_badge_count(None)
        .map_err(|error| format!("Clear Dock badge failed: {error}"))
}

/// The observer must not keep the process alive once the last user window is
/// gone. Inventory comes from the host window map; the destroyed window is
/// already removed when this runs for its own Destroyed event.
pub fn close_if_no_user_window<R: Runtime>(app: &AppHandle<R>) {
    let has_user_window = app
        .webview_windows()
        .keys()
        .any(|label| label != OBSERVER_LABEL);
    if has_user_window {
        return;
    }
    let Some(observer) = app.get_webview_window(OBSERVER_LABEL) else {
        return;
    };
    if let Err(error) = observer.destroy() {
        eprintln!("Close Dock badge observer failed: {error}");
    }
}

// This command and `connect_desktop_server` are synchronous, so both execute
// on the Tauri IPC thread. On macOS that is the main thread, where
// `set_badge_count` applies immediately; keeping them synchronous preserves
// the shared guard order as the actual Dock write order. Do not make either
// asynchronous without moving both writes into one main-thread context.
#[tauri::command]
pub fn apply_dock_badge(
    window: WebviewWindow,
    launch: State<'_, DesktopLaunch>,
    source_address: String,
    task_count: u32,
) -> Result<(), String> {
    if window.label() != OBSERVER_LABEL {
        return Err("Only the Dock badge observer can set the Dock badge.".to_string());
    }
    let source = ServerAddress::parse(&source_address)
        .map_err(|error| format!("Dock badge source address is invalid: {error}"))?;
    let active = launch
        .active_address
        .lock()
        .map_err(|_| "Active server address is unavailable.".to_string())?;
    if active.as_ref() != Some(&source) {
        return Err("Dock badge source address is not the active server.".to_string());
    }
    // Keep the same guard used by activation/clear through the native write.
    window
        .set_badge_count((task_count > 0).then_some(i64::from(task_count)))
        .map_err(|error| format!("Set Dock badge failed: {error}"))
}
