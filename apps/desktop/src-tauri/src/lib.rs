use std::collections::HashMap;
use std::env;
use std::fs::{self, File, OpenOptions};
use std::io::{Read, Seek, SeekFrom, Write};
use std::path::{Component, Path, PathBuf};
use std::sync::Mutex;
use tauri::Manager;
use tauri_plugin_dialog::DialogExt;

mod attention_contract {
    include!(concat!(env!("OUT_DIR"), "/attention_contract.rs"));
}
mod attention;
mod attention_stream;
mod clipboard;
mod main_window;
mod native_glass;
mod os_notifications;
mod output_files;
mod settings;
mod speech;
#[cfg(target_os = "linux")]
mod speech_linux;

const GUI_LOG_MAX_BYTES: u64 = 10 * 1024 * 1024;
const GUI_LOG_RETAIN_BYTES: u64 = 5 * 1024 * 1024;
const GUI_LOG_MAX_ENTRY_BYTES: usize = 64 * 1024;
static GUI_LOG_WRITES: Mutex<()> = Mutex::new(());

#[derive(serde::Serialize)]
#[serde(rename_all = "camelCase")]
struct NativeContext {
    server_endpoint: String,
    platform: String,
    home_path: String,
}

#[derive(Clone, serde::Deserialize, serde::Serialize)]
#[serde(rename_all = "camelCase")]
struct AttentionNotificationActivation {
    id: String,
    target: attention::Target,
    #[serde(rename = "questionBatchNotificationID", skip_serializing_if = "Option::is_none")]
    question_batch_notification_id: Option<String>,
}

#[derive(serde::Deserialize, PartialEq, Eq, Hash)]
#[serde(rename_all = "camelCase")]
struct SessionGroupDisclosureKey {
    storage_namespace: String,
    project_id: String,
    category: String,
}

#[derive(Clone, Copy, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "camelCase")]
struct SessionGroupDisclosure {
    needs_attention: Option<bool>,
    active: Option<bool>,
    inactive: Option<bool>,
}

#[derive(Default)]
struct SessionGroupDisclosureState {
    entries: Mutex<HashMap<SessionGroupDisclosureKey, SessionGroupDisclosure>>,
}

#[tauri::command]
fn read_session_group_disclosure(
    state: tauri::State<'_, SessionGroupDisclosureState>,
    key: SessionGroupDisclosureKey,
) -> Result<Option<SessionGroupDisclosure>, String> {
    validate_session_group_disclosure_key(&key)?;
    Ok(state
        .entries
        .lock()
        .map_err(|_| "Session group disclosure state poisoned".to_string())?
        .get(&key)
        .copied())
}

#[tauri::command]
fn write_session_group_disclosure(
    state: tauri::State<'_, SessionGroupDisclosureState>,
    key: SessionGroupDisclosureKey,
    disclosure: SessionGroupDisclosure,
) -> Result<(), String> {
    validate_session_group_disclosure_key(&key)?;
    state
        .entries
        .lock()
        .map_err(|_| "Session group disclosure state poisoned".to_string())?
        .insert(key, disclosure);
    Ok(())
}

fn validate_session_group_disclosure_key(key: &SessionGroupDisclosureKey) -> Result<(), String> {
    if key.storage_namespace.is_empty() {
        return Err("Session group disclosure requires a server storage namespace.".into());
    }
    if key.project_id.is_empty() {
        return Err("Session group disclosure requires a Project ID.".into());
    }
    if !matches!(key.category.as_str(), "main" | "subagent") {
        return Err("Session group disclosure category is invalid.".into());
    }
    Ok(())
}

#[tauri::command]
fn resolve_native_context(
    launch: tauri::State<'_, settings::DesktopLaunch>,
) -> Result<NativeContext, String> {
    let address = launch.active_address.lock().expect("address lock poisoned");
    let address = address
        .as_ref()
        .ok_or("Desktop settings require recovery and restart.")?;
    Ok(NativeContext {
        server_endpoint: address.as_str().to_string(),
        platform: platform().to_string(),
        home_path: home_dir()?.to_string_lossy().to_string(),
    })
}

#[tauri::command]
fn resolve_native_platform() -> String {
    platform().to_string()
}

#[tauri::command]
fn self_update_supported() -> bool {
    self_update_supported_for_platform()
}

// The Tauri Linux updater only services AppImage bundles, so deb and plain-binary
// launches (where APPIMAGE is unset) cannot self-update and must fall back to the
// system package manager. macOS and Windows installs always self-update.
fn self_update_supported_for_platform() -> bool {
    if std::env::consts::OS == "linux" {
        return std::env::var_os("APPIMAGE").is_some();
    }
    true
}

#[tauri::command]
async fn select_directory(app: tauri::AppHandle, title: String) -> Result<Option<String>, String> {
    let (sender, receiver) = tokio::sync::oneshot::channel();
    app.dialog()
        .file()
        .set_title(title)
        .pick_folder(move |selection| {
            let result = selection
                .map(|path| {
                    path.into_path()
                        .map(|path| path.to_string_lossy().to_string())
                        .map_err(|error| format!("Directory picker returned invalid path: {error}"))
                })
                .transpose();
            let _ = sender.send(result);
        });
    receiver
        .await
        .map_err(|_| "Directory picker closed before returning a result.".to_string())?
}

#[derive(serde::Deserialize)]
struct FilePickerFilter {
    name: String,
    extensions: Vec<String>,
}

#[derive(serde::Deserialize)]
#[serde(rename_all = "camelCase")]
struct SaveDestination {
    directory: Option<PathBuf>,
    file_name: Option<String>,
}

#[tauri::command]
async fn select_file(
    app: tauri::AppHandle,
    title: String,
    filter: Option<FilePickerFilter>,
    save_destination: Option<SaveDestination>,
) -> Result<Option<String>, String> {
    let (sender, receiver) = tokio::sync::oneshot::channel();
    let mut dialog = app.dialog().file().set_title(title);
    if let Some(filter) = filter {
        let extensions: Vec<_> = filter.extensions.iter().map(String::as_str).collect();
        dialog = dialog.add_filter(filter.name, &extensions);
    }
    let complete = move |selection: Option<tauri_plugin_dialog::FilePath>| {
        let result = selection
            .map(|path| {
                path.into_path()
                    .map(|path| path.to_string_lossy().to_string())
                    .map_err(|error| format!("File picker returned invalid path: {error}"))
            })
            .transpose();
        let _ = sender.send(result);
    };
    if let Some(destination) = save_destination {
        if let Some(directory) = destination.directory {
            dialog = dialog.set_directory(directory);
        }
        if let Some(file_name) = destination.file_name {
            dialog = dialog.set_file_name(file_name);
        }
        dialog.save_file(complete);
    } else {
        dialog.pick_file(complete);
    }
    receiver
        .await
        .map_err(|_| "File picker closed before returning a result.".to_string())?
}

#[tauri::command]
fn file_available(path: String, base_path: String) -> Result<bool, String> {
    let resolved = resolve_user_file_path(&path, &base_path)?;
    match fs::metadata(&resolved) {
        Ok(metadata) => Ok(metadata.is_file()),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(false),
        Err(error) => Err(format!("Read file metadata failed: {error}")),
    }
}

#[tauri::command]
fn open_file_path(path: String, base_path: String) -> Result<(), String> {
    let resolved = resolve_regular_file(&path, &base_path)?;
    tauri_plugin_opener::reveal_item_in_dir(&resolved)
        .map_err(|error| format!("Reveal file failed: {error}"))
}

fn resolve_regular_file(path: &str, base_path: &str) -> Result<PathBuf, String> {
    let resolved = resolve_user_file_path(path, base_path)?;
    require_regular_file(resolved)
}

fn require_regular_file(resolved: PathBuf) -> Result<PathBuf, String> {
    let metadata =
        fs::metadata(&resolved).map_err(|error| format!("Read file metadata failed: {error}"))?;
    if !metadata.is_file() {
        return Err("Path is not a file.".to_string());
    }
    Ok(resolved)
}

#[tauri::command]
async fn open_file_default(target: output_files::OutputFileTarget) -> Result<(), String> {
    tauri::async_runtime::spawn_blocking(move || {
        let resolved = target
            .resolve()?
            .ok_or("Base path is required for relative file paths.")?;
        let resolved = require_regular_file(resolved)?;
        tauri_plugin_opener::open_path(&resolved, None::<&str>)
            .map_err(|error| format!("Open file failed: {error}"))
    })
    .await
    .map_err(|error| format!("File opener failed: {error}"))?
}

#[tauri::command]
fn open_external_url(url: String) -> Result<(), String> {
    validate_external_url(&url)?;
    tauri_plugin_opener::open_url(url, None::<&str>)
        .map_err(|error| format!("Open external link failed: {error}"))
}

#[tauri::command]
fn append_gui_log(entry: String) -> Result<(), String> {
    let _write = GUI_LOG_WRITES.lock().expect("GUI log write lock poisoned");
    let entry_bytes = entry.as_bytes();
    if entry_bytes.len() > GUI_LOG_MAX_ENTRY_BYTES {
        return Err("GUI log entry exceeds maximum size.".to_string());
    }
    let path = gui_log_path()?;
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)
            .map_err(|error| format!("Create GUI log directory failed: {error}"))?;
    }
    trim_log_if_needed(&path, entry_bytes.len() as u64 + 1)?;
    let mut file = OpenOptions::new()
        .create(true)
        .append(true)
        .open(&path)
        .map_err(|error| format!("Open GUI log failed: {error}"))?;
    file.write_all(entry_bytes)
        .and_then(|()| file.write_all(b"\n"))
        .map_err(|error| format!("Write GUI log failed: {error}"))
}

#[tauri::command]
async fn apply_native_window_glass(
    app: tauri::AppHandle,
    label: String,
) -> Result<native_glass::NativeGlassStatus, String> {
    if !app.state::<settings::DesktopLaunch>().transparent() {
        return Ok(native_glass::NativeGlassStatus::DisabledByPreferences);
    }
    native_glass::apply_to_label(app, label).await
}

#[tauri::command]
async fn set_native_window_glass_tint(
    app: tauri::AppHandle,
    label: String,
    tint: Option<native_glass::NativeGlassTint>,
) -> Result<native_glass::NativeGlassStatus, String> {
    if !app.state::<settings::DesktopLaunch>().transparent() {
        return Ok(native_glass::NativeGlassStatus::DisabledByPreferences);
    }
    native_glass::set_tint_for_label(app, label, tint).await
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    let context = tauri::generate_context!();
    // WebView2 native file drops disable HTML board dragging on Windows.
    #[cfg(windows)]
    let context = {
        let mut context = context;
        for window in &mut context.config_mut().app.windows {
            window.drag_drop_enabled = false;
        }
        context
    };
    let builder = tauri::Builder::default();
    #[cfg(any(target_os = "linux", target_os = "windows"))]
    let builder = main_window::install_single_instance_plugin(builder);
    #[cfg(target_os = "linux")]
    let builder = builder.plugin(speech_linux::init());
    #[cfg(target_os = "linux")]
    let builder = builder.plugin(attention::window_visibility_plugin());
    builder
        .plugin(tauri_plugin_clipboard_manager::init())
        .plugin(tauri_plugin_dialog::init())
        .plugin(tauri_plugin_opener::init())
        .plugin(tauri_plugin_process::init())
        .plugin(tauri_plugin_store::Builder::new().build())
        .plugin(tauri_plugin_updater::Builder::new().build())
        .manage(os_notifications::State::default())
        .manage(attention::Owner::default())
        .manage(SessionGroupDisclosureState::default())
        .manage(speech::SpeechState::default())
        .manage(main_window::State::initial())
        .on_window_event(|window, event| {
            if matches!(event, tauri::WindowEvent::Destroyed) {
                attention::Owner::window_closed(window.app_handle(), window.label());
                speech::close_window(window);
                if window.label() == "main" {
                    window.state::<main_window::State>().closed();
                }
            } else if matches!(event, tauri::WindowEvent::Focused(true)) {
                attention::Owner::window_focus_gained(
                    window.app_handle().clone(),
                    window.label().to_owned(),
                );
            }
        })
        .on_page_load(|webview, payload| {
            if matches!(payload.event(), tauri::webview::PageLoadEvent::Started) {
                attention::Owner::window_closed(webview.app_handle(), webview.label());
                speech::close_window(&webview.window());
            }
        })
        .setup(|app| {
            let owner =
                settings::SettingsOwner::new(app.path().app_data_dir()?.join("settings.json"));
            let loaded = owner.read(app.handle());
            let launch = settings::DesktopLaunch::from_settings(&loaded);
            app.manage(owner);
            app.manage(launch);
            main_window::open_initial(app.handle()).map_err(std::io::Error::other)?;
            Ok(())
        })
        .invoke_handler(tauri::generate_handler![
            settings::read_desktop_settings,
            settings::change_desktop_setting,
            main_window::dialog_window_defaults,
            settings::connect_desktop_server,
            main_window::open_main_window,
            #[cfg(not(target_os = "linux"))]
            main_window::show_native_dialog_window,
            main_window::complete_main_startup,
            main_window::main_window_ready,
            clipboard::paste_clipboard,
            #[cfg(target_os = "macos")]
            speech::macos::speech_start_microphone,
            #[cfg(target_os = "macos")]
            speech::macos::speech_stop_microphone,
            speech::speech_create,
            speech::speech_append,
            speech::speech_finalize,
            speech::speech_finish,
            speech::speech_cancel,
            speech::speech_upload_original,
            speech::speech_discard,
            speech::speech_save_copy,
            speech::speech_limit_sound,
            resolve_native_context,
            resolve_native_platform,
            read_session_group_disclosure,
            write_session_group_disclosure,
            self_update_supported,
            select_directory,
            select_file,
            file_available,
            output_files::load_output_file,
            open_file_path,
            open_file_default,
            open_external_url,
            append_gui_log,
            os_notifications::notify_manual_compaction,
            attention::register_attention_receiver,
            attention::retry_attention_observation,
            attention::unregister_attention_receiver,
            attention::attention_picker_display,
            attention::attention_toast_closed,
            os_notifications::attention_notification_permission_state,
            os_notifications::request_attention_notification_permission,
            apply_native_window_glass,
            set_native_window_glass_tint,
        ])
        .build(context)
        .expect("error while building the desktop application")
        .run(|app, event| {
            if matches!(event, tauri::RunEvent::Exit) {
                app.state::<attention::Owner>().stop();
            }
            #[cfg(target_os = "macos")]
            if let tauri::RunEvent::Opened { urls } = &event {
                main_window::open_mac_session_link(app, urls.clone());
            }
            #[cfg(target_os = "macos")]
            if matches!(event, tauri::RunEvent::Reopen { .. }) {
                if let Err(error) = main_window::activate_from_os(app, None) {
                    eprintln!("Reopen main window failed: {error}");
                }
            }
        });
}

// clean_path performs the lexical normalization Go's filepath.Clean applies:
// it drops "." segments, collapses redundant separators, and resolves ".."
// against the preceding element without ever ascending past the root. It does
// not touch the filesystem.
fn clean_path(path: &Path) -> PathBuf {
    let mut components: Vec<Component> = Vec::new();
    for component in path.components() {
        match component {
            Component::CurDir => {}
            Component::ParentDir => match components.last() {
                Some(Component::Normal(_)) => {
                    components.pop();
                }
                Some(Component::RootDir) | Some(Component::Prefix(_)) => {}
                _ => components.push(component),
            },
            other => components.push(other),
        }
    }
    let mut cleaned = PathBuf::new();
    for component in components {
        cleaned.push(component.as_os_str());
    }
    if cleaned.as_os_str().is_empty() {
        cleaned.push(".");
    }
    cleaned
}

fn platform() -> &'static str {
    match std::env::consts::OS {
        "linux" => "linux",
        "macos" => "macos",
        "windows" => "windows",
        _ => "unknown",
    }
}

fn resolve_user_file_path(path: &str, base_path: &str) -> Result<PathBuf, String> {
    resolve_file_path(path.trim(), base_path.trim()).map(|path| clean_path(&path))
}

fn resolve_file_path(path: &str, base_path: &str) -> Result<PathBuf, String> {
    if path.is_empty() {
        return Err("File path is required.".to_string());
    }
    let path = PathBuf::from(path);
    if path.is_absolute() {
        return Ok(path);
    }
    if base_path.is_empty() {
        return Err("Base path is required for relative file paths.".to_string());
    }
    let base = PathBuf::from(base_path);
    if !base.is_absolute() {
        return Err("Base path must be absolute.".to_string());
    }
    Ok(base.join(path))
}

fn home_dir() -> Result<PathBuf, String> {
    if let Some(home) = env::var_os("HOME").map(PathBuf::from) {
        return Ok(home);
    }
    if let Some(home) = env::var_os("USERPROFILE").map(PathBuf::from) {
        return Ok(home);
    }
    match (env::var_os("HOMEDRIVE"), env::var_os("HOMEPATH")) {
        (Some(drive), Some(path)) => Ok(PathBuf::from(drive).join(path)),
        _ => Err("HOME is not set; cannot resolve paths.".to_string()),
    }
}

fn validate_external_url(url: &str) -> Result<(), String> {
    let (scheme, _) = url
        .split_once(':')
        .ok_or_else(|| "External link URL is missing a scheme.".to_string())?;
    match scheme.to_ascii_lowercase().as_str() {
        "http" | "https" | "mailto" | "kent" => Ok(()),
        _ => Err("External link protocol is not allowed.".to_string()),
    }
}

fn gui_log_path() -> Result<PathBuf, String> {
    Ok(home_dir()?.join(".kent").join("gui").join("desktop.log"))
}

fn trim_log_if_needed(path: &Path, append_bytes: u64) -> Result<(), String> {
    let metadata = match fs::metadata(path) {
        Ok(metadata) => metadata,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(error) => return Err(format!("Read GUI log metadata failed: {error}")),
    };
    if metadata.len().saturating_add(append_bytes) <= GUI_LOG_MAX_BYTES {
        return Ok(());
    }
    let retain_bytes = GUI_LOG_RETAIN_BYTES.min(metadata.len());
    let mut file =
        File::open(path).map_err(|error| format!("Open GUI log for trimming failed: {error}"))?;
    file.seek(SeekFrom::End(-(retain_bytes as i64)))
        .map_err(|error| format!("Seek GUI log failed: {error}"))?;
    let mut retained = Vec::new();
    file.read_to_end(&mut retained)
        .map_err(|error| format!("Read GUI log tail failed: {error}"))?;
    fs::write(path, retained).map_err(|error| format!("Trim GUI log failed: {error}"))
}

#[cfg(test)]
mod tests {
    use super::clean_path;
    use std::path::{Path, PathBuf};

    #[cfg(unix)]
    #[test]
    fn clean_path_resolves_dot_and_parent_segments() {
        assert_eq!(
            clean_path(Path::new("/tmp/./kent//root/../root")),
            PathBuf::from("/tmp/kent/root")
        );
    }
}
