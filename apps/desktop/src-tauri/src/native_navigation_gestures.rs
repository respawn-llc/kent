use std::fmt::Display;
use std::sync::{Arc, Mutex};

use serde::{Deserialize, Serialize};
use tauri::{AppHandle, Emitter, Manager, Runtime};

const HISTORY_GESTURE_PROGRESS_EVENT: &str = "app://history-gesture-progress";

#[derive(Clone, Copy, Deserialize)]
#[serde(rename_all = "camelCase")]
struct SurfaceBounds {
    x: f64,
    y: f64,
    width: f64,
    height: f64,
}

#[derive(Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HistoryGesturePolicy {
    overlay_presented: bool,
    can_go_back: bool,
    can_go_forward: bool,
    protected_surfaces: Vec<SurfaceBounds>,
}

impl Default for HistoryGesturePolicy {
    fn default() -> Self {
        Self {
            overlay_presented: true,
            can_go_back: false,
            can_go_forward: false,
            protected_surfaces: Vec::new(),
        }
    }
}

#[derive(Default)]
pub struct NativeHistoryGestureState {
    policy: Arc<Mutex<HistoryGesturePolicy>>,
}

impl NativeHistoryGestureState {
    fn update_policy(&self, policy: HistoryGesturePolicy) -> Result<(), String> {
        validate_policy(&policy)?;
        *self
            .policy
            .lock()
            .map_err(|_| "History gesture policy lock poisoned.".to_string())? = policy;
        Ok(())
    }
}

#[tauri::command]
pub fn update_history_gesture_policy(
    state: tauri::State<'_, NativeHistoryGestureState>,
    policy: HistoryGesturePolicy,
) -> Result<(), String> {
    state.update_policy(policy)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "lowercase")]
enum HistoryGestureDirection {
    Back,
    Forward,
}

#[derive(Clone, Copy, Serialize)]
#[serde(rename_all = "lowercase")]
enum HistoryGesturePhase {
    Tracking,
    Completed,
    Cancelled,
}

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct HistoryGestureProgress {
    direction: HistoryGestureDirection,
    progress: f64,
    phase: HistoryGesturePhase,
}

pub fn install_for_main_window<R: Runtime>(app: &AppHandle<R>) {
    let Some(window) = app.get_webview_window("main") else {
        report_setup_failure("The main webview window was not found.");
        return;
    };
    let app = app.clone();
    let policy = app.state::<NativeHistoryGestureState>().policy.clone();
    if let Err(error) = window.with_webview(move |webview| {
        let result = install_for_webview(&app, policy, webview);
        if let Err(error) = result {
            report_setup_failure(error);
        }
    }) {
        report_setup_failure(format!("Schedule native gesture setup failed: {error}"));
    }
}

#[cfg(target_os = "macos")]
fn install_for_webview<R: Runtime>(
    app: &AppHandle<R>,
    policy: Arc<Mutex<HistoryGesturePolicy>>,
    webview: tauri::webview::PlatformWebview,
) -> Result<(), String> {
    macos::install(app, policy, webview)
}

#[cfg(target_os = "linux")]
fn install_for_webview<R: Runtime>(
    app: &AppHandle<R>,
    policy: Arc<Mutex<HistoryGesturePolicy>>,
    webview: tauri::webview::PlatformWebview,
) -> Result<(), String> {
    linux::install(app, policy, webview)
}

#[cfg(windows)]
fn install_for_webview<R: Runtime>(
    app: &AppHandle<R>,
    policy: Arc<Mutex<HistoryGesturePolicy>>,
    webview: tauri::webview::PlatformWebview,
) -> Result<(), String> {
    windows::install(app, policy, webview)
}

fn validate_policy(policy: &HistoryGesturePolicy) -> Result<(), String> {
    if policy.protected_surfaces.iter().any(|surface| {
        !surface.x.is_finite()
            || !surface.y.is_finite()
            || !surface.width.is_finite()
            || !surface.height.is_finite()
            || surface.width <= 0.0
            || surface.height <= 0.0
    }) {
        return Err("History gesture surface bounds must be finite and non-empty.".to_string());
    }
    Ok(())
}

fn policy_allows(
    policy: &HistoryGesturePolicy,
    direction: HistoryGestureDirection,
    x: f64,
    y: f64,
) -> bool {
    let available = match direction {
        HistoryGestureDirection::Back => policy.can_go_back,
        HistoryGestureDirection::Forward => policy.can_go_forward,
    };
    available
        && !policy.overlay_presented
        && !policy.protected_surfaces.iter().any(|surface| {
            x >= surface.x
                && x <= surface.x + surface.width
                && y >= surface.y
                && y <= surface.y + surface.height
        })
}

fn direction_for_delta(delta_x: f64) -> Option<HistoryGestureDirection> {
    match delta_x.total_cmp(&0.0) {
        std::cmp::Ordering::Greater => Some(HistoryGestureDirection::Back),
        std::cmp::Ordering::Less => Some(HistoryGestureDirection::Forward),
        std::cmp::Ordering::Equal => None,
    }
}

fn emit_progress<R: Runtime>(
    app: &AppHandle<R>,
    direction: HistoryGestureDirection,
    progress: f64,
    phase: HistoryGesturePhase,
) {
    if !progress.is_finite() {
        report_event_failure("Native history gesture progress was not finite.");
        return;
    }
    let event = HistoryGestureProgress {
        direction,
        progress: progress.clamp(0.0, 1.0),
        phase,
    };
    if let Err(error) = app.emit_to("main", HISTORY_GESTURE_PROGRESS_EVENT, event) {
        report_event_failure(format!(
            "Emit native history gesture progress failed: {error}"
        ));
    }
}

fn report_setup_failure(error: impl Display) {
    let diagnostic = format!("Native history gesture setup failed: {error}");

    #[cfg(debug_assertions)]
    panic!("{diagnostic}");

    #[cfg(not(debug_assertions))]
    if let Err(log_error) = crate::append_gui_log(diagnostic.clone()) {
        eprintln!("{diagnostic}; writing the desktop log failed: {log_error}");
    }
}

fn report_event_failure(error: impl Display) {
    let diagnostic = format!("Native history gesture event failed: {error}");
    if let Err(log_error) = crate::append_gui_log(diagnostic.clone()) {
        eprintln!("{diagnostic}; writing the desktop log failed: {log_error}");
    }
}

#[cfg(target_os = "macos")]
mod macos {
    use std::cell::RefCell;
    use std::rc::Rc;
    use std::sync::{Arc, Mutex};

    use block2::RcBlock;
    use objc2::rc::Retained;
    use objc2::runtime::AnyObject;
    use objc2::runtime::Bool;
    use objc2::MainThreadMarker;
    use objc2_app_kit::{NSEvent, NSEventMask, NSEventPhase, NSView, NSWindow};
    use objc2_core_foundation::CGFloat;
    use tauri::{AppHandle, Runtime};

    use super::{
        direction_for_delta, emit_progress, policy_allows, report_event_failure,
        HistoryGestureDirection, HistoryGesturePhase, HistoryGesturePolicy,
    };

    struct LocalEventMonitor(Retained<AnyObject>);

    impl Drop for LocalEventMonitor {
        fn drop(&mut self) {
            unsafe {
                NSEvent::removeMonitor(&self.0);
            }
        }
    }

    thread_local! {
        static EVENT_MONITOR: RefCell<Option<LocalEventMonitor>> = const { RefCell::new(None) };
    }

    #[derive(Clone, Copy)]
    enum GestureDisposition {
        Ignored,
        Tracking {
            direction: HistoryGestureDirection,
            cancelled: bool,
            ended: bool,
        },
    }

    pub(super) fn install<R: Runtime>(
        app: &AppHandle<R>,
        policy: Arc<Mutex<HistoryGesturePolicy>>,
        webview: tauri::webview::PlatformWebview,
    ) -> Result<(), String> {
        let native_webview = unsafe { &*webview.inner().cast::<objc2_web_kit::WKWebView>() };
        unsafe {
            native_webview.setAllowsBackForwardNavigationGestures(false);
        }
        let window = unsafe { &*webview.ns_window().cast::<NSWindow>() };
        let window_number = window.windowNumber();
        let webview_pointer = webview.inner() as usize;
        let app = app.clone();
        let disposition = Rc::new(RefCell::new(None::<GestureDisposition>));
        let event_monitor = Rc::clone(&disposition);
        let handler = RcBlock::new(
            move |event_pointer: std::ptr::NonNull<NSEvent>| -> *mut NSEvent {
                let event = unsafe { event_pointer.as_ref() };
                if event.windowNumber() != window_number || !event.hasPreciseScrollingDeltas() {
                    return event_pointer.as_ptr();
                }

                let phase = event.phase();
                let current_disposition = *event_monitor.borrow();
                match current_disposition {
                    Some(GestureDisposition::Tracking { .. }) => {
                        return std::ptr::null_mut();
                    }
                    Some(GestureDisposition::Ignored) => {
                        if phase.contains(NSEventPhase::Ended)
                            || phase.contains(NSEventPhase::Cancelled)
                        {
                            *event_monitor.borrow_mut() = None;
                        }
                        return event_pointer.as_ptr();
                    }
                    None => {}
                }

                if !phase.contains(NSEventPhase::Began)
                    || !NSEvent::isSwipeTrackingFromScrollEventsEnabled()
                {
                    return event_pointer.as_ptr();
                }
                let Some(direction) = direction_for_delta(event.scrollingDeltaX()) else {
                    *event_monitor.borrow_mut() = Some(GestureDisposition::Ignored);
                    return event_pointer.as_ptr();
                };
                let webview = unsafe { &*(webview_pointer as *const NSView) };
                let point = webview.convertPoint_fromView(event.locationInWindow(), None);
                let bounds = webview.bounds();
                let y = if webview.isFlipped() {
                    point.y
                } else {
                    bounds.size.height - point.y
                };
                let current_policy = match policy.lock() {
                    Ok(policy) => policy.clone(),
                    Err(_) => {
                        report_event_failure("History gesture policy lock poisoned.");
                        *event_monitor.borrow_mut() = Some(GestureDisposition::Ignored);
                        return event_pointer.as_ptr();
                    }
                };
                if !policy_allows(&current_policy, direction, point.x, y) {
                    *event_monitor.borrow_mut() = Some(GestureDisposition::Ignored);
                    return event_pointer.as_ptr();
                }

                *event_monitor.borrow_mut() = Some(GestureDisposition::Tracking {
                    direction,
                    cancelled: false,
                    ended: false,
                });
                let app = app.clone();
                let tracking_disposition = Rc::clone(&event_monitor);
                let tracking_handler = RcBlock::new(
                    move |amount: CGFloat,
                          phase: NSEventPhase,
                          is_complete: Bool,
                          _stop: std::ptr::NonNull<Bool>| {
                        let mut disposition = tracking_disposition.borrow_mut();
                        let Some(GestureDisposition::Tracking {
                            direction,
                            cancelled,
                            ended,
                        }) = *disposition
                        else {
                            return;
                        };
                        if phase.contains(NSEventPhase::Ended) {
                            if let Some(GestureDisposition::Tracking { ended, .. }) =
                                disposition.as_mut()
                            {
                                *ended = true;
                            }
                        }
                        let cancellation_started =
                            phase.contains(NSEventPhase::MayBegin) && !cancelled;
                        if cancellation_started {
                            if let Some(GestureDisposition::Tracking { cancelled, .. }) =
                                disposition.as_mut()
                            {
                                *cancelled = true;
                            }
                            emit_progress(&app, direction, 0.0, HistoryGesturePhase::Cancelled);
                        }
                        let cancelled = cancelled || cancellation_started;
                        if is_complete.as_bool() {
                            *disposition = None;
                            let completed =
                                (ended || phase.contains(NSEventPhase::Ended)) && !cancelled;
                            if completed {
                                emit_progress(&app, direction, 1.0, HistoryGesturePhase::Completed);
                            } else if !cancelled {
                                emit_progress(&app, direction, 0.0, HistoryGesturePhase::Cancelled);
                            }
                        } else if !cancelled {
                            emit_progress(
                                &app,
                                direction,
                                amount.abs(),
                                HistoryGesturePhase::Tracking,
                            );
                        }
                    },
                );
                event.trackSwipeEventWithOptions_dampenAmountThresholdMin_max_usingHandler(
                    objc2_app_kit::NSEventSwipeTrackingOptions::empty(),
                    -1.0,
                    1.0,
                    &tracking_handler,
                );
                std::ptr::null_mut()
            },
        );
        let Some(monitor) = (unsafe {
            NSEvent::addLocalMonitorForEventsMatchingMask_handler(
                NSEventMask::ScrollWheel,
                &handler,
            )
        }) else {
            return Err("Register macOS scroll-event monitor failed.".to_string());
        };
        let Some(_main_thread) = MainThreadMarker::new() else {
            unsafe {
                NSEvent::removeMonitor(&monitor);
            }
            return Err(
                "Register macOS scroll-event monitor must run on the main thread.".to_string(),
            );
        };
        EVENT_MONITOR.with(|current| {
            let mut current = current.borrow_mut();
            if current.is_some() {
                unsafe {
                    NSEvent::removeMonitor(&monitor);
                }
                return Err("macOS scroll-event monitor is already installed.".to_string());
            }
            *current = Some(LocalEventMonitor(monitor));
            Ok(())
        })
    }
}

#[cfg(target_os = "linux")]
mod linux {
    use std::cell::RefCell;
    use std::sync::{Arc, Mutex};

    use gtk::glib;
    use gtk::prelude::*;

    use tauri::{AppHandle, Runtime};
    use webkit2gtk::{SettingsExt, WebViewExt};

    use super::{
        direction_for_delta, emit_progress, policy_allows, report_event_failure,
        HistoryGestureDirection, HistoryGesturePhase, HistoryGesturePolicy,
    };

    #[derive(Clone, Copy)]
    enum GestureDisposition {
        Ignored,
        Pending {
            x: f64,
            y: f64,
        },
        Tracking {
            direction: HistoryGestureDirection,
            distance: f64,
            reversed: bool,
        },
        Cancelled,
    }

    pub(super) fn install<R: Runtime>(
        app: &AppHandle<R>,
        policy: Arc<Mutex<HistoryGesturePolicy>>,
        webview: tauri::webview::PlatformWebview,
    ) -> Result<(), String> {
        let native_webview = webview.inner();
        let settings = native_webview
            .settings()
            .ok_or_else(|| "Resolve WebKitGTK settings failed.".to_string())?;
        settings.set_enable_back_forward_navigation_gestures(false);
        native_webview.add_events(gdk::EventMask::TOUCHPAD_GESTURE_MASK);
        let app = app.clone();
        let disposition = RefCell::new(None::<GestureDisposition>);
        native_webview.connect_event(move |widget, event| {
            let Some(swipe) = event.downcast_ref::<gdk::EventTouchpadSwipe>() else {
                return glib::Propagation::Proceed;
            };
            if swipe.n_fingers() != 2 {
                return glib::Propagation::Proceed;
            }
            let event_phase = swipe.as_ref().phase;
            let (x, y) = swipe.position();
            let (delta_x, _) = swipe.delta();
            match event_phase {
                gdk::ffi::GDK_TOUCHPAD_GESTURE_PHASE_BEGIN => {
                    let current_policy = match policy.lock() {
                        Ok(policy) => policy.clone(),
                        Err(_) => {
                            report_event_failure("History gesture policy lock poisoned.");
                            *disposition.borrow_mut() = Some(GestureDisposition::Ignored);
                            return glib::Propagation::Proceed;
                        }
                    };
                    if current_policy.overlay_presented
                        || !current_policy.can_go_back && !current_policy.can_go_forward
                        || current_policy.protected_surfaces.iter().any(|surface| {
                            x >= surface.x
                                && x <= surface.x + surface.width
                                && y >= surface.y
                                && y <= surface.y + surface.height
                        })
                    {
                        *disposition.borrow_mut() = Some(GestureDisposition::Ignored);
                    } else {
                        *disposition.borrow_mut() = Some(GestureDisposition::Pending { x, y });
                    }
                    glib::Propagation::Proceed
                }
                gdk::ffi::GDK_TOUCHPAD_GESTURE_PHASE_UPDATE => {
                    let mut current = disposition.borrow_mut();
                    match *current {
                        Some(GestureDisposition::Ignored) => glib::Propagation::Proceed,
                        Some(GestureDisposition::Cancelled) => glib::Propagation::Stop,
                        Some(GestureDisposition::Pending { x, y }) => {
                            let Some(direction) = direction_for_delta(delta_x) else {
                                return glib::Propagation::Proceed;
                            };
                            let current_policy = match policy.lock() {
                                Ok(policy) => policy.clone(),
                                Err(_) => {
                                    report_event_failure("History gesture policy lock poisoned.");
                                    *current = Some(GestureDisposition::Ignored);
                                    return glib::Propagation::Proceed;
                                }
                            };
                            if !policy_allows(&current_policy, direction, x, y) {
                                *current = Some(GestureDisposition::Ignored);
                                return glib::Propagation::Proceed;
                            }
                            *current = Some(GestureDisposition::Tracking {
                                direction,
                                distance: delta_x,
                                reversed: false,
                            });
                            let width = f64::from(widget.allocated_width()).max(1.0);
                            emit_progress(
                                &app,
                                direction,
                                (delta_x.abs() / (width * 0.35)).clamp(0.0, 1.0),
                                HistoryGesturePhase::Tracking,
                            );
                            glib::Propagation::Stop
                        }
                        Some(GestureDisposition::Tracking {
                            direction,
                            distance,
                            reversed,
                        }) => {
                            let distance = distance + delta_x;
                            let reversed = reversed
                                || direction_for_delta(distance)
                                    .is_some_and(|next| next != direction);
                            let current_policy = match policy.lock() {
                                Ok(policy) => policy.clone(),
                                Err(_) => {
                                    report_event_failure("History gesture policy lock poisoned.");
                                    *current = Some(GestureDisposition::Cancelled);
                                    emit_progress(
                                        &app,
                                        direction,
                                        0.0,
                                        HistoryGesturePhase::Cancelled,
                                    );
                                    return glib::Propagation::Stop;
                                }
                            };
                            if current_policy.overlay_presented
                                || !policy_allows(&current_policy, direction, x, y)
                                || reversed
                            {
                                *current = Some(GestureDisposition::Cancelled);
                                emit_progress(&app, direction, 0.0, HistoryGesturePhase::Cancelled);
                                return glib::Propagation::Stop;
                            }
                            *current = Some(GestureDisposition::Tracking {
                                direction,
                                distance,
                                reversed,
                            });
                            let width = f64::from(widget.allocated_width()).max(1.0);
                            emit_progress(
                                &app,
                                direction,
                                (distance.abs() / (width * 0.35)).clamp(0.0, 1.0),
                                HistoryGesturePhase::Tracking,
                            );
                            glib::Propagation::Stop
                        }
                        None => glib::Propagation::Proceed,
                    }
                }
                gdk::ffi::GDK_TOUCHPAD_GESTURE_PHASE_END => {
                    let mut current = disposition.borrow_mut();
                    let previous = current.take();
                    if let Some(GestureDisposition::Tracking {
                        direction,
                        distance,
                        reversed,
                    }) = previous
                    {
                        let completed = !reversed
                            && direction_for_delta(distance).is_some_and(|next| next == direction);
                        emit_progress(
                            &app,
                            direction,
                            if completed { 1.0 } else { 0.0 },
                            if completed {
                                HistoryGesturePhase::Completed
                            } else {
                                HistoryGesturePhase::Cancelled
                            },
                        );
                        glib::Propagation::Stop
                    } else if matches!(previous, Some(GestureDisposition::Cancelled)) {
                        glib::Propagation::Stop
                    } else {
                        glib::Propagation::Proceed
                    }
                }
                gdk::ffi::GDK_TOUCHPAD_GESTURE_PHASE_CANCEL => {
                    let previous = disposition.borrow_mut().take();
                    if let Some(GestureDisposition::Tracking { direction, .. }) = previous {
                        emit_progress(&app, direction, 0.0, HistoryGesturePhase::Cancelled);
                        glib::Propagation::Stop
                    } else if matches!(previous, Some(GestureDisposition::Cancelled)) {
                        glib::Propagation::Stop
                    } else {
                        glib::Propagation::Proceed
                    }
                }
                _ => glib::Propagation::Proceed,
            }
        });
        Ok(())
    }
}

#[cfg(windows)]
mod windows {
    use std::ffi::c_void;
    use std::sync::{Arc, Mutex};

    use tauri::{AppHandle, Runtime};
    use webview2_com::Microsoft::Web::WebView2::Win32::ICoreWebView2Settings6;
    use windows::core::{w, Interface, PCSTR};
    use windows::Win32::Foundation::{BOOL, HWND, LPARAM, LRESULT, WPARAM};
    use windows::Win32::Graphics::Gdi::ScreenToClient;
    use windows::Win32::System::LibraryLoader::{GetModuleHandleW, GetProcAddress};
    use windows::Win32::UI::Controls::{POINTER_TYPE_INFO, POINTER_TYPE_INFO_0};
    use windows::Win32::UI::HiDpi::GetDpiForWindow;
    use windows::Win32::UI::Input::Pointer::{
        GetPointerFrameTouchInfo, GetPointerInfo, GetPointerType, SkipPointerFrameMessages,
        POINTER_INFO, POINTER_TOUCH_INFO,
    };
    use windows::Win32::UI::InteractionContext::{
        CreateInteractionContext, DestroyInteractionContext,
        RegisterOutputCallbackInteractionContext, SetInteractionConfigurationInteractionContext,
        HINTERACTIONCONTEXT, INTERACTION_CONFIGURATION_FLAGS,
        INTERACTION_CONFIGURATION_FLAG_MANIPULATION,
        INTERACTION_CONFIGURATION_FLAG_MANIPULATION_TRANSLATION_X,
        INTERACTION_CONFIGURATION_FLAG_MANIPULATION_TRANSLATION_Y,
        INTERACTION_CONTEXT_CONFIGURATION, INTERACTION_CONTEXT_OUTPUT, INTERACTION_FLAG_BEGIN,
        INTERACTION_FLAG_CANCEL, INTERACTION_FLAG_END, INTERACTION_ID_MANIPULATION,
    };
    use windows::Win32::UI::Shell::{
        DefSubclassProc, RemoveWindowSubclass, SetWindowSubclass, SUBCLASSPROC,
    };
    use windows::Win32::UI::WindowsAndMessaging::{
        POINTER_INPUT_TYPE, PT_TOUCHPAD, WM_NCDESTROY, WM_POINTERCAPTURECHANGED, WM_POINTERDOWN,
        WM_POINTERUP, WM_POINTERUPDATE,
    };

    use super::{
        direction_for_delta, emit_progress, policy_allows, report_event_failure,
        HistoryGestureDirection, HistoryGesturePhase, HistoryGesturePolicy,
    };

    const SUBCLASS_ID: usize = 0x4b45_4e54;
    const MAX_POINTERS_PER_FRAME: u32 = 5;
    // Windows exports this Windows 11 API only by ordinal.
    const PROCESS_POINTER_FRAMES_INTERACTION_CONTEXT2_ORDINAL: usize = 2507;

    type ProcessPointerFramesInteractionContext2Fn =
        unsafe extern "system" fn(
            HINTERACTIONCONTEXT,
            u32,
            u32,
            *const POINTER_TYPE_INFO,
        ) -> windows::core::HRESULT;

    trait HistoryGestureEventSink: Send + Sync {
        fn emit(
            &self,
            direction: HistoryGestureDirection,
            progress: f64,
            phase: HistoryGesturePhase,
        );
    }

    struct AppHistoryGestureEventSink<R: Runtime>(AppHandle<R>);

    impl<R: Runtime> HistoryGestureEventSink for AppHistoryGestureEventSink<R> {
        fn emit(
            &self,
            direction: HistoryGestureDirection,
            progress: f64,
            phase: HistoryGesturePhase,
        ) {
            emit_progress(&self.0, direction, progress, phase);
        }
    }

    struct InteractionContext(HINTERACTIONCONTEXT);

    impl Drop for InteractionContext {
        fn drop(&mut self) {
            if let Err(error) = unsafe { DestroyInteractionContext(self.0) } {
                report_event_failure(format!("Destroy Windows gesture context failed: {error}"));
            }
        }
    }

    struct GestureProgress {
        app: Box<dyn HistoryGestureEventSink>,
        policy: Arc<Mutex<HistoryGesturePolicy>>,
        origin: Option<(f64, f64)>,
        direction: Option<HistoryGestureDirection>,
        cancelled: bool,
        capture: bool,
        interaction_complete: bool,
    }

    struct GestureTracker {
        interaction_context: InteractionContext,
        candidate_pointer_id: Option<u32>,
        progress: Arc<Mutex<GestureProgress>>,
    }

    #[link(name = "user32")]
    extern "system" {
        fn RegisterTouchpadCapableWindow(hwnd: HWND, enable: BOOL) -> BOOL;
    }

    fn unregister_touchpad_window(hwnd: HWND) {
        if !unsafe { RegisterTouchpadCapableWindow(hwnd, BOOL(0)) }.as_bool() {
            report_event_failure("Unregister the main window for Precision Touchpad input failed.");
        }
    }

    pub(super) fn install<R: Runtime>(
        app: &AppHandle<R>,
        policy: Arc<Mutex<HistoryGesturePolicy>>,
        webview: tauri::webview::PlatformWebview,
    ) -> Result<(), String> {
        let core_webview = unsafe {
            webview
                .controller()
                .CoreWebView2()
                .map_err(|error| format!("Resolve WebView2 instance failed: {error}"))?
        };
        let settings = unsafe {
            core_webview
                .Settings()
                .map_err(|error| format!("Resolve WebView2 settings failed: {error}"))?
        };
        let settings = settings
            .cast::<ICoreWebView2Settings6>()
            .map_err(|error| format!("Resolve WebView2 swipe settings failed: {error}"))?;
        unsafe {
            settings
                .SetIsSwipeNavigationEnabled(false)
                .map_err(|error| format!("Disable WebView2 swipe navigation failed: {error}"))?;
        }

        let hwnd = webview
            .window()
            .hwnd()
            .map_err(|error| format!("Resolve native window handle failed: {error}"))?;
        let interaction_context =
            InteractionContext(unsafe { CreateInteractionContext() }.map_err(|error| {
                format!("Create Windows touchpad gesture context failed: {error}")
            })?);
        let configuration = [INTERACTION_CONTEXT_CONFIGURATION {
            interactionId: INTERACTION_ID_MANIPULATION,
            enable: INTERACTION_CONFIGURATION_FLAGS(
                INTERACTION_CONFIGURATION_FLAG_MANIPULATION.0
                    | INTERACTION_CONFIGURATION_FLAG_MANIPULATION_TRANSLATION_X.0
                    | INTERACTION_CONFIGURATION_FLAG_MANIPULATION_TRANSLATION_Y.0,
            ),
        }];
        unsafe {
            SetInteractionConfigurationInteractionContext(interaction_context.0, &configuration)
                .map_err(|error| {
                    format!("Configure Windows touchpad gesture context failed: {error}")
                })?;
        }

        let progress = Arc::new(Mutex::new(GestureProgress {
            app: Box::new(AppHistoryGestureEventSink(app.clone())),
            policy,
            origin: None,
            direction: None,
            cancelled: false,
            capture: false,
            interaction_complete: false,
        }));
        let mut tracker = Box::new(GestureTracker {
            interaction_context,
            candidate_pointer_id: None,
            progress,
        });
        let tracker_pointer = (&mut *tracker) as *mut GestureTracker;
        unsafe {
            RegisterOutputCallbackInteractionContext(
                tracker.interaction_context.0,
                Some(interaction_output),
                Some(Arc::as_ptr(&tracker.progress).cast()),
            )
            .map_err(|error| format!("Register Windows gesture output callback failed: {error}"))?;
        }

        if !unsafe { RegisterTouchpadCapableWindow(hwnd, BOOL(1)) }.as_bool() {
            return Err(
                "Register the main window for Precision Touchpad input failed.".to_string(),
            );
        }
        if !unsafe {
            SetWindowSubclass(
                hwnd,
                Some(window_subclass),
                SUBCLASS_ID,
                tracker_pointer as usize,
            )
        }
        .as_bool()
        {
            unregister_touchpad_window(hwnd);
            return Err("Register the Windows touchpad message handler failed.".to_string());
        }
        Box::leak(tracker);
        Ok(())
    }

    unsafe extern "system" fn window_subclass(
        hwnd: HWND,
        message: u32,
        wparam: WPARAM,
        lparam: LPARAM,
        _subclass_id: usize,
        reference_data: usize,
    ) -> LRESULT {
        let tracker_pointer = reference_data as *mut GestureTracker;
        let tracker = unsafe { &mut *tracker_pointer };
        if message == WM_NCDESTROY {
            unsafe {
                if !RemoveWindowSubclass(hwnd, Some(window_subclass), SUBCLASS_ID).as_bool() {
                    report_event_failure("Remove the Windows touchpad message handler failed.");
                }
                unregister_touchpad_window(hwnd);
                drop(Box::from_raw(tracker_pointer));
            }
            return unsafe { DefSubclassProc(hwnd, message, wparam, lparam) };
        }

        if message == WM_POINTERCAPTURECHANGED {
            tracker.reset();
            return unsafe { DefSubclassProc(hwnd, message, wparam, lparam) };
        }

        if matches!(message, WM_POINTERDOWN | WM_POINTERUPDATE | WM_POINTERUP) {
            let pointer_id = (wparam.0 & 0xffff) as u32;
            if let Some(pointer_info) = pointer_info(pointer_id) {
                if pointer_info.pointerType == PT_TOUCHPAD {
                    let position = match client_position(hwnd, pointer_info) {
                        Ok(position) => position,
                        Err(error) => {
                            report_event_failure(error);
                            return unsafe { DefSubclassProc(hwnd, message, wparam, lparam) };
                        }
                    };
                    if message == WM_POINTERDOWN && tracker.candidate_pointer_id.is_none() {
                        let policy_state = match tracker.progress.lock() {
                            Ok(progress) => progress.policy.clone(),
                            Err(_) => {
                                report_event_failure("History gesture state lock poisoned.");
                                return unsafe { DefSubclassProc(hwnd, message, wparam, lparam) };
                            }
                        };
                        let policy = match policy_state.lock() {
                            Ok(policy) => policy.clone(),
                            Err(_) => {
                                report_event_failure("History gesture policy lock poisoned.");
                                return unsafe { DefSubclassProc(hwnd, message, wparam, lparam) };
                            }
                        };
                        let any_direction = policy.can_go_back || policy.can_go_forward;
                        let surface_owns_gesture =
                            policy.protected_surfaces.iter().any(|surface| {
                                position.0 >= surface.x
                                    && position.0 <= surface.x + surface.width
                                    && position.1 >= surface.y
                                    && position.1 <= surface.y + surface.height
                            });
                        if !policy.overlay_presented && any_direction && !surface_owns_gesture {
                            match tracker.progress.lock() {
                                Ok(mut progress) => {
                                    progress.origin = Some(position);
                                    tracker.candidate_pointer_id = Some(pointer_id);
                                }
                                Err(_) => {
                                    report_event_failure("History gesture state lock poisoned.");
                                    return unsafe {
                                        DefSubclassProc(hwnd, message, wparam, lparam)
                                    };
                                }
                            }
                        }
                    }
                    if tracker.candidate_pointer_id.is_some() {
                        if let Err(error) = process_pointer_frame(tracker, pointer_id) {
                            report_event_failure(error);
                            tracker.reset();
                        }
                        let (capture, interaction_complete) = match tracker.progress.lock() {
                            Ok(progress) => (progress.capture, progress.interaction_complete),
                            Err(_) => {
                                report_event_failure("History gesture state lock poisoned.");
                                tracker.reset();
                                (false, false)
                            }
                        };
                        if message == WM_POINTERUP && interaction_complete {
                            tracker.reset();
                        }
                        if capture {
                            return LRESULT(0);
                        }
                    }
                }
            }
        }
        unsafe { DefSubclassProc(hwnd, message, wparam, lparam) }
    }

    fn process_pointer_frame(tracker: &mut GestureTracker, pointer_id: u32) -> Result<(), String> {
        let mut pointer_count = 0;
        unsafe { GetPointerFrameTouchInfo(pointer_id, &mut pointer_count, None) }
            .map_err(|error| format!("Read Precision Touchpad pointer frame failed: {error}"))?;
        if pointer_count == 0 || pointer_count > MAX_POINTERS_PER_FRAME {
            return Err(format!(
                "Precision Touchpad pointer frame had {pointer_count} pointers."
            ));
        }
        let mut touch_info = vec![POINTER_TOUCH_INFO::default(); pointer_count as usize];
        unsafe {
            GetPointerFrameTouchInfo(
                pointer_id,
                &mut pointer_count,
                Some(touch_info.as_mut_ptr()),
            )
            .map_err(|error| format!("Read Precision Touchpad pointer frame failed: {error}"))?;
        }
        let pointer_info: Vec<POINTER_TYPE_INFO> = touch_info
            .into_iter()
            .map(|touch_info| POINTER_TYPE_INFO {
                r#type: touch_info.pointerInfo.pointerType,
                Anonymous: POINTER_TYPE_INFO_0 {
                    touchInfo: touch_info,
                },
            })
            .collect();
        process_pointer_frames_interaction_context2(
            tracker.interaction_context.0,
            pointer_count,
            pointer_info.as_ptr(),
        )?;
        unsafe { SkipPointerFrameMessages(pointer_id) }.map_err(|error| {
            format!("Skip processed Precision Touchpad frame messages failed: {error}")
        })?;
        Ok(())
    }

    fn process_pointer_frames_interaction_context2(
        interaction_context: HINTERACTIONCONTEXT,
        pointer_count: u32,
        pointer_info: *const POINTER_TYPE_INFO,
    ) -> Result<(), String> {
        let ninput = unsafe { GetModuleHandleW(w!("ninput.dll")) }
            .map_err(|error| format!("Resolve Windows touchpad input module failed: {error}"))?;
        let function = unsafe {
            GetProcAddress(
                ninput,
                PCSTR::from_raw(PROCESS_POINTER_FRAMES_INTERACTION_CONTEXT2_ORDINAL as *const u8),
            )
        }
        .ok_or_else(|| {
            "Resolve Windows 11 Precision Touchpad frame processor failed.".to_string()
        })?;
        let function: ProcessPointerFramesInteractionContext2Fn =
            unsafe { std::mem::transmute(function) };
        unsafe { function(interaction_context, 1, pointer_count, pointer_info) }
            .ok()
            .map_err(|error| format!("Process Precision Touchpad pointer frame failed: {error}"))
    }

    unsafe extern "system" fn interaction_output(
        client_data: *const c_void,
        output: *const INTERACTION_CONTEXT_OUTPUT,
    ) {
        if client_data.is_null() || output.is_null() {
            return;
        }
        // SAFETY: the tracker owns this Arc until WM_NCDESTROY destroys the
        // Interaction Context before dropping the tracker.
        let progress = unsafe { &*(client_data as *const Mutex<GestureProgress>) };
        let mut progress = match progress.lock() {
            Ok(progress) => progress,
            Err(_) => {
                report_event_failure("History gesture state lock poisoned.");
                return;
            }
        };
        let output = unsafe { &*output };
        if output.interactionId != INTERACTION_ID_MANIPULATION {
            return;
        }
        let manipulation = unsafe { output.arguments.manipulation };
        let translation_x = f64::from(manipulation.cumulative.translationX);
        let translation_y = f64::from(manipulation.cumulative.translationY);
        let flags = output.interactionFlags;

        if flags.contains(INTERACTION_FLAG_BEGIN) {
            progress.direction = None;
            progress.cancelled = false;
            progress.capture = false;
            progress.interaction_complete = false;
        }
        if flags.contains(INTERACTION_FLAG_CANCEL) {
            if let Some(direction) = progress.direction.filter(|_| !progress.cancelled) {
                progress
                    .app
                    .emit(direction, 0.0, HistoryGesturePhase::Cancelled);
            }
            progress.cancelled = true;
            progress.capture = false;
            progress.interaction_complete = true;
            return;
        }
        if progress.cancelled {
            progress.capture = true;
            if flags.contains(INTERACTION_FLAG_END) {
                progress.interaction_complete = true;
            }
            return;
        }

        if progress.direction.is_none() && translation_x.abs() > translation_y.abs() {
            let Some(direction) = direction_for_delta(translation_x) else {
                if flags.contains(INTERACTION_FLAG_END) {
                    progress.interaction_complete = true;
                }
                return;
            };
            let Some((x, y)) = progress.origin else {
                if flags.contains(INTERACTION_FLAG_END) {
                    progress.interaction_complete = true;
                }
                return;
            };
            let policy = match progress.policy.lock() {
                Ok(policy) => policy.clone(),
                Err(_) => {
                    report_event_failure("History gesture policy lock poisoned.");
                    progress.cancelled = true;
                    progress.capture = true;
                    if flags.contains(INTERACTION_FLAG_END) {
                        progress.interaction_complete = true;
                    }
                    return;
                }
            };
            if policy_allows(&policy, direction, x, y) {
                progress.direction = Some(direction);
                progress.capture = true;
            } else {
                progress.cancelled = true;
                progress.capture = true;
            }
        }

        if let Some(direction) = progress.direction {
            let reversed = direction_for_delta(translation_x).is_some_and(|next| next != direction);
            let policy_allows_gesture = match progress.policy.lock() {
                Ok(policy) => progress
                    .origin
                    .is_some_and(|(x, y)| policy_allows(&policy, direction, x, y)),
                Err(_) => {
                    report_event_failure("History gesture policy lock poisoned.");
                    false
                }
            };
            if (reversed || !policy_allows_gesture) && !progress.cancelled {
                progress
                    .app
                    .emit(direction, 0.0, HistoryGesturePhase::Cancelled);
                progress.cancelled = true;
            }
            if progress.cancelled {
                progress.capture = true;
                if flags.contains(INTERACTION_FLAG_END) {
                    progress.interaction_complete = true;
                }
                return;
            }

            progress.app.emit(
                direction,
                (translation_x.abs() / 160.0).clamp(0.0, 1.0),
                HistoryGesturePhase::Tracking,
            );
            progress.capture = true;
            if flags.contains(INTERACTION_FLAG_END) {
                progress
                    .app
                    .emit(direction, 1.0, HistoryGesturePhase::Completed);
                progress.capture = true;
                progress.interaction_complete = true;
            }
        } else if flags.contains(INTERACTION_FLAG_END) {
            progress.interaction_complete = true;
        }
    }

    fn pointer_info(pointer_id: u32) -> Option<POINTER_INFO> {
        let mut pointer_type = POINTER_INPUT_TYPE::default();
        if unsafe { GetPointerType(pointer_id, &mut pointer_type) }.is_err()
            || pointer_type != PT_TOUCHPAD
        {
            return None;
        }
        let mut info = POINTER_INFO::default();
        unsafe { GetPointerInfo(pointer_id, &mut info) }
            .map(|()| info)
            .map_err(|error| {
                report_event_failure(format!("Read Precision Touchpad pointer failed: {error}"));
                error
            })
            .ok()
    }

    fn client_position(hwnd: HWND, info: POINTER_INFO) -> Result<(f64, f64), String> {
        let mut point = info.ptPixelLocation;
        if !unsafe { ScreenToClient(hwnd, &mut point) }.as_bool() {
            return Err("Convert Precision Touchpad position failed.".to_string());
        }
        let dpi = unsafe { GetDpiForWindow(hwnd) };
        if dpi == 0 {
            return Err("Read main window DPI for touchpad input failed.".to_string());
        }
        let scale = f64::from(dpi) / 96.0;
        Ok((f64::from(point.x) / scale, f64::from(point.y) / scale))
    }

    impl GestureTracker {
        fn reset(&mut self) {
            self.candidate_pointer_id = None;
            match self.progress.lock() {
                Ok(mut progress) => {
                    if !progress.cancelled && !progress.interaction_complete {
                        if let Some(direction) = progress.direction {
                            progress
                                .app
                                .emit(direction, 0.0, HistoryGesturePhase::Cancelled);
                        }
                    }
                    progress.origin = None;
                    progress.direction = None;
                    progress.cancelled = false;
                    progress.capture = false;
                    progress.interaction_complete = false;
                }
                Err(_) => report_event_failure("History gesture state lock poisoned."),
            }
        }
    }
}
