use crate::{attention, main_window, AttentionNotificationActivation};
use std::{
    collections::HashMap,
    sync::{Arc, Mutex},
};
use tauri::Manager;

#[derive(Debug, serde::Serialize)]
#[serde(rename_all = "snake_case")]
pub(super) enum AttentionNotificationPermission {
    Denied,
    Granted,
    Prompt,
    Unsupported,
}

#[derive(Default)]
pub(super) struct State {
    active: Registry,
    next_backend_id: tokio::sync::Mutex<u32>,
}

type Registry = Arc<Mutex<HashMap<String, AttentionNotificationRecord>>>;

struct AttentionNotificationRecord {
    backend_id: u32,
    closer: Arc<dyn AttentionNotificationCloser>,
}

trait AttentionNotificationCloser: Send + Sync {
    fn retire_on_focus_change(&self) -> bool {
        true
    }

    fn close(&self) -> Result<(), String>;
}

pub(super) enum Dismissal {
    Withdrawn,
    FocusChanged,
}

#[tauri::command]
pub(super) async fn notify_manual_compaction(
    app: tauri::AppHandle,
    chat: attention::Chat,
    title: String,
    body: String,
) -> Result<(), String> {
    if title.trim().is_empty() || body.trim().is_empty() {
        return Err("Compaction notification title and body are required.".to_string());
    }
    let activation = AttentionNotificationActivation {
        id: format!("compaction:{}", chat.session_id),
        target: attention::Target::latest(chat),
    };
    send(&app, activation, &title, Some(&body))
        .await
        .map(|_| ())
}

pub(super) async fn send<R: tauri::Runtime>(
    app: &tauri::AppHandle<R>,
    activation: AttentionNotificationActivation,
    title: &str,
    body: Option<&str>,
) -> Result<bool, String> {
    let permission = attention_native_notification_permission_state().await?;
    if cfg!(debug_assertions) && !matches!(permission, AttentionNotificationPermission::Granted) {
        attention::log(
            "System attention skipped",
            &format!("Notification permission: {permission:?}"),
        );
    }
    send_if_granted(permission, async move || {
        let state = app.state::<State>();
        let mut next_backend_id = state.next_backend_id.lock().await;
        *next_backend_id = next_backend_id
            .checked_add(1)
            .expect("Notification backend IDs exhausted");
        let backend_id = *next_backend_id;
        let notice = attention_native_notification(backend_id, title, body);
        let active = state.active.clone();
        let app = app.clone();
        tauri::async_runtime::spawn_blocking(move || {
            if let Err(error) = close_existing_attention_notification_record(
                &active,
                &activation.id,
                Dismissal::Withdrawn,
            ) {
                attention::log("Dismiss previous system attention", &error);
            }
            show_attention_notification(app, active, backend_id, activation, notice)
        })
        .await
        .map_err(|error| error.to_string())?
    })
    .await
}

async fn send_if_granted(
    permission: AttentionNotificationPermission,
    send: impl AsyncFnOnce() -> Result<(), String>,
) -> Result<bool, String> {
    if !matches!(permission, AttentionNotificationPermission::Granted) {
        return Ok(false);
    }
    send().await?;
    Ok(true)
}

pub(super) async fn dismiss<R: tauri::Runtime>(
    app: &tauri::AppHandle<R>,
    id: &str,
    reason: Dismissal,
) -> Result<(), String> {
    let active = app.state::<State>().active.clone();
    let id = id.to_owned();
    tauri::async_runtime::spawn_blocking(move || {
        close_existing_attention_notification_record(&active, &id, reason)
    })
    .await
    .map_err(|error| error.to_string())?
}

pub(super) fn is_active(app: &tauri::AppHandle, id: &str) -> bool {
    app.state::<State>()
        .active
        .lock()
        .expect("Notification registry")
        .contains_key(id)
}

#[tauri::command]
pub(super) async fn attention_notification_permission_state(
) -> Result<AttentionNotificationPermission, String> {
    attention_native_notification_permission_state().await
}

#[tauri::command]
pub(super) async fn request_attention_notification_permission(
) -> Result<AttentionNotificationPermission, String> {
    request_attention_native_notification_permission().await
}

#[cfg(target_os = "macos")]
async fn attention_native_notification_permission_state(
) -> Result<AttentionNotificationPermission, String> {
    tauri::async_runtime::spawn_blocking(|| {
        use mac_usernotifications::{blocking, AuthorizationStatus};

        let settings = blocking::get_notification_settings()
            .map_err(|error| format!("Read native notification permission failed: {error}"))?;
        Ok(match settings.authorization_status {
            AuthorizationStatus::Authorized
            | AuthorizationStatus::Ephemeral
            | AuthorizationStatus::Provisional => AttentionNotificationPermission::Granted,
            AuthorizationStatus::Denied => AttentionNotificationPermission::Denied,
            AuthorizationStatus::NotDetermined => AttentionNotificationPermission::Prompt,
            AuthorizationStatus::Unknown => AttentionNotificationPermission::Unsupported,
        })
    })
    .await
    .map_err(|error| format!("Read native notification permission task failed: {error}"))?
}

#[cfg(target_os = "macos")]
async fn request_attention_native_notification_permission(
) -> Result<AttentionNotificationPermission, String> {
    tauri::async_runtime::spawn_blocking(|| {
        let granted = mac_usernotifications::blocking::request_auth()
            .map_err(|error| format!("Request native notification permission failed: {error}"))?;
        if granted {
            Ok(AttentionNotificationPermission::Granted)
        } else {
            Ok(AttentionNotificationPermission::Denied)
        }
    })
    .await
    .map_err(|error| format!("Request native notification permission task failed: {error}"))?
}

#[cfg(not(target_os = "macos"))]
async fn attention_native_notification_permission_state(
) -> Result<AttentionNotificationPermission, String> {
    Ok(AttentionNotificationPermission::Granted)
}

#[cfg(not(target_os = "macos"))]
async fn request_attention_native_notification_permission(
) -> Result<AttentionNotificationPermission, String> {
    Ok(AttentionNotificationPermission::Granted)
}

fn attention_native_notification(
    backend_id: u32,
    title: &str,
    body: Option<&str>,
) -> notify_rust::Notification {
    let mut notification = notify_rust::Notification::new();
    notification.appname("Kent").summary(title);
    if let Some(body) = body {
        notification.body(body);
    }
    configure_attention_notification_identity(&mut notification, backend_id);
    configure_attention_notification_actions(&mut notification);
    configure_attention_notification_sound(&mut notification);
    notification
}

#[cfg(target_os = "macos")]
fn configure_attention_notification_actions(_notification: &mut notify_rust::Notification) {}

#[cfg(not(target_os = "macos"))]
fn configure_attention_notification_actions(notification: &mut notify_rust::Notification) {
    notification
        .action("default", "Open")
        .action("open", "Open");
}

#[cfg(target_os = "macos")]
fn configure_attention_notification_sound(notification: &mut notify_rust::Notification) {
    notification.sound_name("");
}

#[cfg(not(target_os = "macos"))]
fn configure_attention_notification_sound(_notification: &mut notify_rust::Notification) {}

#[cfg(target_os = "macos")]
fn show_attention_notification<R: tauri::Runtime>(
    app: tauri::AppHandle<R>,
    active: Registry,
    backend_id: u32,
    activation: AttentionNotificationActivation,
    notification: notify_rust::Notification,
) -> Result<(), String> {
    use futures_util::future::{AbortHandle, Abortable};

    let handle = mac_usernotifications::Notification::from(&notification)
        .send_blocking()
        .map_err(|error| format!("Send native attention notification failed: {error}"))?;
    let (abort, registration) = AbortHandle::new_pair();
    insert_attention_notification_record(
        &active,
        activation.id.clone(),
        backend_id,
        Arc::new(MacAttentionNotificationCloser {
            notification_id: handle.notification_id().to_owned(),
            response_registration: handle.response_registration(),
            abort,
        }),
    )?;
    tauri::async_runtime::spawn(async move {
        let Ok(response) = Abortable::new(handle.response(), registration).await else {
            return;
        };
        if remove_attention_notification_record_without_closing(&active, &activation.id, backend_id)
        {
            match response {
                Ok(response) if response.is_default_action() => {
                    main_window::activate_system(&app, activation);
                }
                Ok(_) => {}
                Err(error) => {
                    attention::log("Await native attention notification", &error.to_string())
                }
            }
        }
    });
    Ok(())
}

#[cfg(all(unix, not(target_os = "macos")))]
fn show_attention_notification<R: tauri::Runtime>(
    app: tauri::AppHandle<R>,
    active: Registry,
    backend_id: u32,
    activation: AttentionNotificationActivation,
    notification: notify_rust::Notification,
) -> Result<(), String> {
    let handle = Arc::new(
        notification
            .show()
            .map_err(|error| format!("Send native attention notification failed: {error}"))?,
    );
    insert_attention_notification_record(
        &active,
        activation.id.clone(),
        backend_id,
        Arc::new(UnixAttentionNotificationCloser {
            handle: handle.clone(),
        }),
    )?;
    tauri::async_runtime::spawn(async move {
        handle
            .wait_for_action_async(|response| {
                let was_active = remove_attention_notification_record_without_closing(
                    &active,
                    &activation.id,
                    backend_id,
                );
                let activated = matches!(
                    response,
                    notify_rust::NotificationResponse::Default
                        | notify_rust::NotificationResponse::Action(_)
                        | notify_rust::NotificationResponse::Reply(_)
                );
                if activated && was_active {
                    main_window::activate(&app, activation);
                }
            })
            .await;
    });
    Ok(())
}

#[cfg(windows)]
fn show_attention_notification<R: tauri::Runtime>(
    app: tauri::AppHandle<R>,
    active: Registry,
    backend_id: u32,
    activation: AttentionNotificationActivation,
    notification: notify_rust::Notification,
) -> Result<(), String> {
    let handle = notification
        .show()
        .map_err(|error| format!("Send native attention notification failed: {error}"))?;
    insert_attention_notification_record(
        &active,
        activation.id.clone(),
        backend_id,
        Arc::new(WindowsAttentionNotificationCloser {
            app_id: attention_notification_backend_key(backend_id),
        }),
    )?;
    tauri::async_runtime::spawn_blocking(move || {
        handle.wait_for_action(|action| {
            let was_active = remove_attention_notification_record_without_closing(
                &active,
                &activation.id,
                backend_id,
            );
            if action != "__closed" && was_active {
                main_window::activate(&app, activation);
            }
        });
    });
    Ok(())
}

#[cfg(not(any(unix, windows)))]
fn show_attention_notification<R: tauri::Runtime>(
    _app: tauri::AppHandle<R>,
    _active: Registry,
    _backend_id: u32,
    _activation: AttentionNotificationActivation,
    _notification: notify_rust::Notification,
) -> Result<(), String> {
    Err("Native attention notifications are unsupported on this platform.".to_string())
}

#[cfg(windows)]
fn attention_notification_backend_key(backend_id: u32) -> String {
    format!("kent-attention-{backend_id}")
}

fn insert_attention_notification_record(
    active: &Registry,
    id: String,
    backend_id: u32,
    closer: Arc<dyn AttentionNotificationCloser>,
) -> Result<(), String> {
    active
        .lock()
        .map_err(|err| err.to_string())?
        .insert(id, AttentionNotificationRecord { backend_id, closer });
    Ok(())
}

fn close_existing_attention_notification_record(
    active: &Registry,
    id: &str,
    reason: Dismissal,
) -> Result<(), String> {
    let record = {
        let mut active = active.lock().map_err(|err| err.to_string())?;
        if matches!(reason, Dismissal::FocusChanged)
            && active
                .get(id)
                .is_some_and(|record| !record.closer.retire_on_focus_change())
        {
            // A click already received by the delegate still needs this backend ID.
            return Ok(());
        }
        active.remove(id)
    };
    record.map_or(Ok(()), |record| record.closer.close())
}

fn remove_attention_notification_record_without_closing(
    active: &Registry,
    id: &str,
    backend_id: u32,
) -> bool {
    let mut active = active.lock().expect("Notification registry poisoned");
    if active
        .get(id)
        .is_some_and(|record| record.backend_id == backend_id)
    {
        return active.remove(id).is_some();
    }
    false
}

#[cfg(all(unix, not(target_os = "macos")))]
fn configure_attention_notification_identity(
    _notification: &mut notify_rust::Notification,
    _backend_id: u32,
) {
    // The Linux notification server assigns the ID; a supplied ID replaces
    // an existing notification in the server's shared namespace.
}

#[cfg(windows)]
fn configure_attention_notification_identity(
    notification: &mut notify_rust::Notification,
    backend_id: u32,
) {
    notification.id(backend_id);
    notification.app_id(&attention_notification_backend_key(backend_id));
}

#[cfg(not(any(all(unix, not(target_os = "macos")), windows)))]
fn configure_attention_notification_identity(
    _notification: &mut notify_rust::Notification,
    _backend_id: u32,
) {
}

#[cfg(target_os = "macos")]
struct MacAttentionNotificationCloser {
    notification_id: String,
    response_registration: mac_usernotifications::ResponseRegistration,
    abort: futures_util::future::AbortHandle,
}

#[cfg(target_os = "macos")]
impl AttentionNotificationCloser for MacAttentionNotificationCloser {
    fn retire_on_focus_change(&self) -> bool {
        self.response_registration.retire_unless_default_received()
    }

    fn close(&self) -> Result<(), String> {
        self.abort.abort();
        mac_usernotifications::blocking::cancel_pending(&self.notification_id);
        mac_usernotifications::blocking::close_delivered(&self.notification_id);
        Ok(())
    }
}

#[cfg(all(unix, not(target_os = "macos")))]
struct UnixAttentionNotificationCloser {
    handle: Arc<notify_rust::NotificationHandle>,
}

#[cfg(all(unix, not(target_os = "macos")))]
impl AttentionNotificationCloser for UnixAttentionNotificationCloser {
    fn close(&self) -> Result<(), String> {
        tauri::async_runtime::block_on(self.handle.close_async());
        Ok(())
    }
}

#[cfg(windows)]
struct WindowsAttentionNotificationCloser {
    app_id: String,
}

#[cfg(windows)]
impl AttentionNotificationCloser for WindowsAttentionNotificationCloser {
    fn close(&self) -> Result<(), String> {
        use windows::core::HSTRING;
        use windows::UI::Notifications::ToastNotificationManager;

        ToastNotificationManager::History()
            .and_then(|history| history.ClearWithId(&HSTRING::from(&self.app_id)))
            .map_err(|error| format!("Remove native attention notification failed: {error}"))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicBool, Ordering};

    #[tokio::test]
    async fn denied_attention_permission_prevents_an_os_send() {
        let mut sent = false;
        let delivered = send_if_granted(AttentionNotificationPermission::Denied, async || {
            sent = true;
            Ok(())
        })
        .await
        .unwrap();
        assert!(!delivered);
        assert!(!sent);
    }

    struct RecordingAttentionNotificationCloser {
        closed: Arc<AtomicBool>,
    }

    impl AttentionNotificationCloser for RecordingAttentionNotificationCloser {
        fn close(&self) -> Result<(), String> {
            self.closed.store(true, Ordering::SeqCst);
            Ok(())
        }
    }

    struct ClickReceived;

    impl AttentionNotificationCloser for ClickReceived {
        fn retire_on_focus_change(&self) -> bool {
            false
        }

        fn close(&self) -> Result<(), String> {
            Err("close failed".into())
        }
    }

    #[test]
    fn focus_change_preserves_an_accepted_click_until_consumed_once() {
        let state = State::default();
        insert_attention_notification_record(
            &state.active,
            "clicked".into(),
            1,
            Arc::new(ClickReceived),
        )
        .unwrap();
        close_existing_attention_notification_record(
            &state.active,
            "clicked",
            Dismissal::FocusChanged,
        )
        .unwrap();
        assert!(remove_attention_notification_record_without_closing(
            &state.active,
            "clicked",
            1
        ));
        assert!(!remove_attention_notification_record_without_closing(
            &state.active,
            "clicked",
            1
        ));
    }

    #[test]
    fn withdrawal_releases_only_its_own_record_even_if_close_fails() {
        let state = State::default();
        let other_closed = Arc::new(AtomicBool::new(false));
        insert_attention_notification_record(
            &state.active,
            "failed".into(),
            1,
            Arc::new(ClickReceived),
        )
        .unwrap();
        insert_attention_notification_record(
            &state.active,
            "other".into(),
            2,
            Arc::new(RecordingAttentionNotificationCloser {
                closed: other_closed.clone(),
            }),
        )
        .unwrap();

        assert!(close_existing_attention_notification_record(
            &state.active,
            "failed",
            Dismissal::Withdrawn,
        )
        .is_err());
        assert!(!remove_attention_notification_record_without_closing(
            &state.active,
            "failed",
            1
        ));
        assert!(remove_attention_notification_record_without_closing(
            &state.active,
            "other",
            2
        ));
        assert!(!other_closed.load(Ordering::SeqCst));
    }

    #[test]
    fn remove_attention_notification_closes_native_surface() {
        let state = State::default();
        let closed = Arc::new(AtomicBool::new(false));
        insert_attention_notification_record(
            &state.active,
            "test".into(),
            1,
            Arc::new(RecordingAttentionNotificationCloser {
                closed: closed.clone(),
            }),
        )
        .expect("insert notification");

        close_existing_attention_notification_record(
            &state.active,
            "test",
            Dismissal::FocusChanged,
        )
        .expect("remove notification");

        assert!(closed.load(Ordering::SeqCst));
        assert!(state.active.lock().expect("active lock").is_empty());
    }

    #[test]
    fn activated_attention_notification_removal_does_not_close_native_surface() {
        let state = State::default();
        let closed = Arc::new(AtomicBool::new(false));
        insert_attention_notification_record(
            &state.active,
            "test".into(),
            1,
            Arc::new(RecordingAttentionNotificationCloser {
                closed: closed.clone(),
            }),
        )
        .expect("insert notification");

        assert!(remove_attention_notification_record_without_closing(
            &state.active,
            "test",
            1
        ));

        assert!(!closed.load(Ordering::SeqCst));
        assert!(state.active.lock().expect("active lock").is_empty());
    }

    #[test]
    fn replacing_attention_notification_closes_previous_surface_before_insert() {
        let state = State::default();
        let first_closed = Arc::new(AtomicBool::new(false));
        let second_closed = Arc::new(AtomicBool::new(false));
        insert_attention_notification_record(
            &state.active,
            "test".into(),
            1,
            Arc::new(RecordingAttentionNotificationCloser {
                closed: first_closed.clone(),
            }),
        )
        .expect("insert first notification");

        close_existing_attention_notification_record(&state.active, "test", Dismissal::Withdrawn)
            .expect("close previous");

        insert_attention_notification_record(
            &state.active,
            "test".into(),
            2,
            Arc::new(RecordingAttentionNotificationCloser {
                closed: second_closed.clone(),
            }),
        )
        .expect("replace notification");

        assert!(first_closed.load(Ordering::SeqCst));
        assert!(!second_closed.load(Ordering::SeqCst));
        close_existing_attention_notification_record(&state.active, "test", Dismissal::Withdrawn)
            .expect("remove replacement");
        assert!(second_closed.load(Ordering::SeqCst));
    }

    #[test]
    fn stale_attention_notification_callback_does_not_remove_replacement() {
        let state = State::default();
        let first_closed = Arc::new(AtomicBool::new(false));
        let second_closed = Arc::new(AtomicBool::new(false));
        insert_attention_notification_record(
            &state.active,
            "test".into(),
            1,
            Arc::new(RecordingAttentionNotificationCloser {
                closed: first_closed.clone(),
            }),
        )
        .expect("insert first notification");
        close_existing_attention_notification_record(&state.active, "test", Dismissal::Withdrawn)
            .expect("close previous");
        insert_attention_notification_record(
            &state.active,
            "test".into(),
            2,
            Arc::new(RecordingAttentionNotificationCloser {
                closed: second_closed.clone(),
            }),
        )
        .expect("replace notification");

        assert!(!remove_attention_notification_record_without_closing(
            &state.active,
            "test",
            1
        ));

        assert!(first_closed.load(Ordering::SeqCst));
        assert!(!second_closed.load(Ordering::SeqCst));
        assert!(remove_attention_notification_record_without_closing(
            &state.active,
            "test",
            2
        ));
        assert!(!second_closed.load(Ordering::SeqCst));
    }
}
