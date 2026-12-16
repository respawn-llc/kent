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

#[derive(Clone, Copy, Deserialize)]
#[serde(rename_all = "camelCase")]
struct SidebarGesturePolicy {
    bounds: SurfaceBounds,
    close_available: bool,
}

#[derive(Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HistoryGesturePolicy {
    overlay_presented: bool,
    can_go_back: bool,
    can_go_forward: bool,
    protected_surfaces: Vec<SurfaceBounds>,
    sidebar: Option<SidebarGesturePolicy>,
}

impl Default for HistoryGesturePolicy {
    fn default() -> Self {
        Self {
            overlay_presented: true,
            can_go_back: false,
            can_go_forward: false,
            protected_surfaces: Vec::new(),
            sidebar: None,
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

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(tag = "kind", rename_all = "camelCase")]
enum HistoryGestureIntent {
    History { direction: HistoryGestureDirection },
    SidebarDismissal,
}

impl HistoryGestureIntent {
    fn direction(self) -> HistoryGestureDirection {
        match self {
            Self::History { direction } => direction,
            Self::SidebarDismissal => HistoryGestureDirection::Back,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum GesturePolicyDecision {
    Denied,
    Pending,
    Allowed(HistoryGestureIntent),
}

#[derive(Clone, Copy, Debug, Serialize)]
#[serde(rename_all = "lowercase")]
enum HistoryGesturePhase {
    Tracking,
    Completed,
    Cancelled,
}

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct HistoryGestureProgress {
    intent: HistoryGestureIntent,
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
    let valid_bounds = |surface: &SurfaceBounds| {
        surface.x.is_finite()
            && surface.y.is_finite()
            && surface.width.is_finite()
            && surface.height.is_finite()
            && surface.width > 0.0
            && surface.height > 0.0
    };
    if policy
        .protected_surfaces
        .iter()
        .any(|surface| !valid_bounds(surface))
        || policy
            .sidebar
            .is_some_and(|sidebar| !valid_bounds(&sidebar.bounds))
    {
        return Err("History gesture surface bounds must be finite and non-empty.".to_string());
    }
    Ok(())
}

fn gesture_policy_decision(
    policy: &HistoryGesturePolicy,
    direction: Option<HistoryGestureDirection>,
    origin: (f64, f64),
) -> GesturePolicyDecision {
    let contains = |surface: &SurfaceBounds| {
        origin.0 >= surface.x
            && origin.0 <= surface.x + surface.width
            && origin.1 >= surface.y
            && origin.1 <= surface.y + surface.height
    };
    if policy.overlay_presented || policy.protected_surfaces.iter().any(contains) {
        return GesturePolicyDecision::Denied;
    }

    if let Some(sidebar) = policy.sidebar.filter(|sidebar| contains(&sidebar.bounds)) {
        return match (sidebar.close_available, direction) {
            (true, None) => GesturePolicyDecision::Pending,
            (true, Some(HistoryGestureDirection::Back)) => {
                GesturePolicyDecision::Allowed(HistoryGestureIntent::SidebarDismissal)
            }
            _ => GesturePolicyDecision::Denied,
        };
    }

    match direction {
        Some(direction)
            if match direction {
                HistoryGestureDirection::Back => policy.can_go_back,
                HistoryGestureDirection::Forward => policy.can_go_forward,
            } =>
        {
            GesturePolicyDecision::Allowed(HistoryGestureIntent::History { direction })
        }
        Some(_) => GesturePolicyDecision::Denied,
        None if policy.can_go_back || policy.can_go_forward => GesturePolicyDecision::Pending,
        None => GesturePolicyDecision::Denied,
    }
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
    intent: HistoryGestureIntent,
    progress: f64,
    phase: HistoryGesturePhase,
) {
    if !progress.is_finite() {
        report_event_failure("Native history gesture progress was not finite.");
        return;
    }
    let event = HistoryGestureProgress {
        intent,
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
    #[cfg(debug_assertions)]
    use std::cell::Cell;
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
        direction_for_delta, emit_progress, gesture_policy_decision, report_event_failure,
        GesturePolicyDecision, HistoryGestureDirection, HistoryGestureIntent, HistoryGesturePhase,
        HistoryGesturePolicy,
    };

    #[cfg(debug_assertions)]
    fn trace_progress_emission(
        remaining: &Cell<u8>,
        direction: HistoryGestureDirection,
        progress: f64,
        phase: HistoryGesturePhase,
    ) {
        let count = remaining.get();
        if count == 0 {
            return;
        }
        remaining.set(count - 1);
        eprintln!(
            "[history-gesture-debug] progress emission direction={direction:?} progress={progress:.3} phase={phase:?}"
        );
    }

    fn device_delta_x(delta_x: CGFloat, direction_inverted: bool) -> CGFloat {
        if direction_inverted {
            -delta_x
        } else {
            delta_x
        }
    }

    fn mac_direction_for_delta(delta_x: f64) -> Option<HistoryGestureDirection> {
        if delta_x == 0.0 {
            None
        } else {
            // AppKit's scroll-delta sign is opposite the macOS page-history swipe direction.
            direction_for_delta(-delta_x)
        }
    }

    fn tracking_completed(
        direction: HistoryGestureDirection,
        direction_delta: f64,
        cancelled: bool,
    ) -> bool {
        !cancelled
            && mac_direction_for_delta(direction_delta)
                .is_some_and(|amount_direction| amount_direction == direction)
    }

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
        Candidate {
            origin: (f64, f64),
            delta_x: f64,
            delta_y: f64,
        },
        Ignored,
        Tracking {
            intent: HistoryGestureIntent,
            cancelled: bool,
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
        #[cfg(debug_assertions)]
        let scroll_trace_remaining = Rc::new(Cell::new(32_u8));
        #[cfg(debug_assertions)]
        let callback_trace_remaining = Rc::new(Cell::new(16_u8));
        #[cfg(debug_assertions)]
        let progress_trace_remaining = Rc::new(Cell::new(16_u8));
        let event_monitor = Rc::clone(&disposition);
        #[cfg(debug_assertions)]
        let event_scroll_trace_remaining = Rc::clone(&scroll_trace_remaining);
        #[cfg(debug_assertions)]
        let event_callback_trace_remaining = Rc::clone(&callback_trace_remaining);
        #[cfg(debug_assertions)]
        let event_progress_trace_remaining = Rc::clone(&progress_trace_remaining);
        let handler = RcBlock::new(
            move |event_pointer: std::ptr::NonNull<NSEvent>| -> *mut NSEvent {
                let event = unsafe { event_pointer.as_ref() };
                #[cfg(debug_assertions)]
                if event.hasPreciseScrollingDeltas() {
                    let remaining = event_scroll_trace_remaining.get();
                    if remaining > 0 {
                        event_scroll_trace_remaining.set(remaining - 1);
                        let phase = event.phase();
                        eprintln!(
                            "[history-gesture-debug] scroll window={} expected={} began={} changed={} ended={} cancelled={} may_begin={} inverted={} dx={:.3} dy={:.3}",
                            event.windowNumber(),
                            window_number,
                            phase.contains(NSEventPhase::Began),
                            phase.contains(NSEventPhase::Changed),
                            phase.contains(NSEventPhase::Ended),
                            phase.contains(NSEventPhase::Cancelled),
                            phase.contains(NSEventPhase::MayBegin),
                            event.isDirectionInvertedFromDevice(),
                            event.scrollingDeltaX(),
                            event.scrollingDeltaY(),
                        );
                    }
                }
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
                    Some(GestureDisposition::Candidate { .. })
                        if phase.contains(NSEventPhase::Ended)
                            || phase.contains(NSEventPhase::Cancelled) =>
                    {
                        *event_monitor.borrow_mut() = None;
                        return event_pointer.as_ptr();
                    }
                    _ => {}
                }

                let (origin, delta_x, delta_y) = match current_disposition {
                    Some(GestureDisposition::Candidate {
                        origin,
                        delta_x,
                        delta_y,
                    }) => (
                        origin,
                        delta_x
                            + device_delta_x(
                                event.scrollingDeltaX(),
                                event.isDirectionInvertedFromDevice(),
                            ),
                        delta_y + event.scrollingDeltaY(),
                    ),
                    None => {
                        if (!phase.contains(NSEventPhase::MayBegin)
                            && !phase.contains(NSEventPhase::Began))
                            || !NSEvent::isSwipeTrackingFromScrollEventsEnabled()
                        {
                            return event_pointer.as_ptr();
                        }
                        let webview = unsafe { &*(webview_pointer as *const NSView) };
                        let point = webview.convertPoint_fromView(event.locationInWindow(), None);
                        let bounds = webview.bounds();
                        let y = if webview.isFlipped() {
                            point.y
                        } else {
                            bounds.size.height - point.y
                        };
                        (
                            (point.x, y),
                            device_delta_x(
                                event.scrollingDeltaX(),
                                event.isDirectionInvertedFromDevice(),
                            ),
                            event.scrollingDeltaY(),
                        )
                    }
                    Some(GestureDisposition::Ignored)
                    | Some(GestureDisposition::Tracking { .. }) => return event_pointer.as_ptr(),
                };

                let direction_is_decided =
                    phase.contains(NSEventPhase::Began) || phase.contains(NSEventPhase::Changed);
                if delta_x.abs() <= delta_y.abs() {
                    #[cfg(debug_assertions)]
                    eprintln!(
                        "[history-gesture-debug] axis-undecided dx={delta_x:.3} dy={delta_y:.3}"
                    );
                    let current_policy = match policy.lock() {
                        Ok(policy) => policy.clone(),
                        Err(_) => {
                            report_event_failure("History gesture policy lock poisoned.");
                            *event_monitor.borrow_mut() = Some(GestureDisposition::Ignored);
                            return event_pointer.as_ptr();
                        }
                    };
                    if gesture_policy_decision(&current_policy, None, origin)
                        == GesturePolicyDecision::Denied
                    {
                        *event_monitor.borrow_mut() = Some(GestureDisposition::Ignored);
                        return event_pointer.as_ptr();
                    }
                    *event_monitor.borrow_mut() = Some(GestureDisposition::Candidate {
                        origin,
                        delta_x,
                        delta_y,
                    });
                    return event_pointer.as_ptr();
                }
                if !direction_is_decided {
                    *event_monitor.borrow_mut() = Some(GestureDisposition::Candidate {
                        origin,
                        delta_x,
                        delta_y,
                    });
                    return event_pointer.as_ptr();
                }
                let Some(direction) = mac_direction_for_delta(delta_x) else {
                    #[cfg(debug_assertions)]
                    eprintln!("[history-gesture-debug] zero-horizontal-direction");
                    *event_monitor.borrow_mut() = Some(GestureDisposition::Ignored);
                    return event_pointer.as_ptr();
                };
                let current_policy = match policy.lock() {
                    Ok(policy) => policy.clone(),
                    Err(_) => {
                        report_event_failure("History gesture policy lock poisoned.");
                        *event_monitor.borrow_mut() = Some(GestureDisposition::Ignored);
                        return event_pointer.as_ptr();
                    }
                };
                let decision = gesture_policy_decision(&current_policy, Some(direction), origin);
                #[cfg(debug_assertions)]
                eprintln!(
                    "[history-gesture-debug] admission direction={direction:?} decision={decision:?} back={} forward={} overlay={} surfaces={}",
                    current_policy.can_go_back,
                    current_policy.can_go_forward,
                    current_policy.overlay_presented,
                    current_policy.protected_surfaces.len(),
                );
                let GesturePolicyDecision::Allowed(intent) = decision else {
                    *event_monitor.borrow_mut() = Some(GestureDisposition::Ignored);
                    return event_pointer.as_ptr();
                };

                *event_monitor.borrow_mut() = Some(GestureDisposition::Tracking {
                    intent,
                    cancelled: false,
                });
                let app = app.clone();
                let tracking_policy = Arc::clone(&policy);
                let tracking_disposition = Rc::clone(&event_monitor);
                let direction_inverted = event.isDirectionInvertedFromDevice();
                #[cfg(debug_assertions)]
                let tracking_trace_remaining = Rc::clone(&event_callback_trace_remaining);
                #[cfg(debug_assertions)]
                let progress_trace_remaining = Rc::clone(&event_progress_trace_remaining);
                #[cfg(debug_assertions)]
                let tracking_callback_traced = Rc::new(Cell::new(false));
                #[cfg(debug_assertions)]
                let callback_traced = Rc::clone(&tracking_callback_traced);
                let tracking_handler = RcBlock::new(
                    move |amount: CGFloat,
                          phase: NSEventPhase,
                          is_complete: Bool,
                          _stop: std::ptr::NonNull<Bool>| {
                        #[cfg(debug_assertions)]
                        if (!callback_traced.replace(true) || is_complete.as_bool())
                            && tracking_trace_remaining.get() > 0
                        {
                            tracking_trace_remaining
                                .set(tracking_trace_remaining.get().saturating_sub(1));
                            eprintln!(
                                "[history-gesture-debug] tracking intent={intent:?} amount={amount:.3} inverted={direction_inverted} ended={} cancelled={} may_begin={} complete={}",
                                phase.contains(NSEventPhase::Ended),
                                phase.contains(NSEventPhase::Cancelled),
                                phase.contains(NSEventPhase::MayBegin),
                                is_complete.as_bool(),
                            );
                        }
                        let mut disposition = tracking_disposition.borrow_mut();
                        let Some(GestureDisposition::Tracking {
                            intent,
                            cancelled: was_cancelled,
                        }) = *disposition
                        else {
                            return;
                        };
                        let policy_allows_gesture = match tracking_policy.lock() {
                            Ok(current_policy) => {
                                gesture_policy_decision(
                                    &current_policy,
                                    Some(intent.direction()),
                                    origin,
                                ) == GesturePolicyDecision::Allowed(intent)
                            }
                            Err(_) => {
                                report_event_failure("History gesture policy lock poisoned.");
                                false
                            }
                        };
                        let direction_delta = device_delta_x(amount, direction_inverted);
                        let reversed = mac_direction_for_delta(direction_delta)
                            .is_some_and(|amount_direction| amount_direction != intent.direction());
                        let cancellation_started = !was_cancelled
                            && (phase.contains(NSEventPhase::MayBegin)
                                || !policy_allows_gesture
                                || reversed);
                        let cancelled = was_cancelled || cancellation_started;
                        if cancellation_started {
                            if let Some(GestureDisposition::Tracking { cancelled, .. }) =
                                disposition.as_mut()
                            {
                                *cancelled = true;
                            }
                            #[cfg(debug_assertions)]
                            trace_progress_emission(
                                &progress_trace_remaining,
                                intent.direction(),
                                0.0,
                                HistoryGesturePhase::Cancelled,
                            );
                            emit_progress(&app, intent, 0.0, HistoryGesturePhase::Cancelled);
                        }
                        if is_complete.as_bool() {
                            *disposition = None;
                            let completed =
                                tracking_completed(intent.direction(), direction_delta, cancelled);
                            if completed {
                                #[cfg(debug_assertions)]
                                trace_progress_emission(
                                    &progress_trace_remaining,
                                    intent.direction(),
                                    1.0,
                                    HistoryGesturePhase::Completed,
                                );
                                emit_progress(&app, intent, 1.0, HistoryGesturePhase::Completed);
                            } else if !cancelled {
                                #[cfg(debug_assertions)]
                                trace_progress_emission(
                                    &progress_trace_remaining,
                                    intent.direction(),
                                    0.0,
                                    HistoryGesturePhase::Cancelled,
                                );
                                emit_progress(&app, intent, 0.0, HistoryGesturePhase::Cancelled);
                            }
                        } else if !cancelled {
                            #[cfg(debug_assertions)]
                            trace_progress_emission(
                                &progress_trace_remaining,
                                intent.direction(),
                                amount.abs(),
                                HistoryGesturePhase::Tracking,
                            );
                            emit_progress(
                                &app,
                                intent,
                                amount.abs(),
                                HistoryGesturePhase::Tracking,
                            );
                        }
                    },
                );
                event.trackSwipeEventWithOptions_dampenAmountThresholdMin_max_usingHandler(
                    objc2_app_kit::NSEventSwipeTrackingOptions::LockDirection,
                    -1.0,
                    1.0,
                    &tracking_handler,
                );
                #[cfg(debug_assertions)]
                eprintln!(
                    "[history-gesture-debug] AppKit tracking started direction={direction:?}"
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
        direction_for_delta, emit_progress, gesture_policy_decision, report_event_failure,
        GesturePolicyDecision, HistoryGestureIntent, HistoryGesturePhase, HistoryGesturePolicy,
    };

    #[derive(Clone, Copy)]
    enum GestureDisposition {
        Ignored,
        Pending {
            x: f64,
            y: f64,
        },
        Tracking {
            intent: HistoryGestureIntent,
            distance: f64,
            reversed: bool,
            origin: (f64, f64),
        },
        Cancelled,
    }

    pub(super) fn install<R: Runtime>(
        app: &AppHandle<R>,
        policy: Arc<Mutex<HistoryGesturePolicy>>,
        webview: tauri::webview::PlatformWebview,
    ) -> Result<(), String> {
        let native_webview = webview.inner();
        let settings = WebViewExt::settings(&native_webview)
            .ok_or_else(|| "Resolve WebKitGTK settings failed.".to_string())?;
        settings.set_enable_back_forward_navigation_gestures(false);
        native_webview.add_events(gdk::EventMask::TOUCHPAD_GESTURE_MASK);
        let app = app.clone();
        let disposition = RefCell::new(None::<GestureDisposition>);
        native_webview.connect_event(move |widget, event| {
            let Some(swipe) = event.downcast_ref::<gdk::EventTouchpadSwipe>() else {
                return glib::Propagation::Proceed;
            };
            if swipe.n_fingers() < 3 {
                return glib::Propagation::Proceed;
            }
            let event_phase = i32::from(swipe.as_ref().phase);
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
                    if gesture_policy_decision(&current_policy, None, (x, y))
                        == GesturePolicyDecision::Denied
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
                            let decision =
                                gesture_policy_decision(&current_policy, Some(direction), (x, y));
                            let GesturePolicyDecision::Allowed(intent) = decision else {
                                *current = Some(GestureDisposition::Ignored);
                                return glib::Propagation::Proceed;
                            };
                            *current = Some(GestureDisposition::Tracking {
                                intent,
                                distance: delta_x,
                                reversed: false,
                                origin: (x, y),
                            });
                            let width = f64::from(widget.allocated_width()).max(1.0);
                            let progress_span = match intent {
                                HistoryGestureIntent::History { .. } => width * 0.35,
                                HistoryGestureIntent::SidebarDismissal => current_policy
                                    .sidebar
                                    .map_or(width, |sidebar| sidebar.bounds.width),
                            };
                            emit_progress(
                                &app,
                                intent,
                                (delta_x.abs() / progress_span).clamp(0.0, 1.0),
                                HistoryGesturePhase::Tracking,
                            );
                            glib::Propagation::Stop
                        }
                        Some(GestureDisposition::Tracking {
                            intent,
                            distance,
                            reversed,
                            origin,
                        }) => {
                            let distance = distance + delta_x;
                            let reversed = reversed
                                || direction_for_delta(distance)
                                    .is_some_and(|next| next != intent.direction());
                            let current_policy = match policy.lock() {
                                Ok(policy) => policy.clone(),
                                Err(_) => {
                                    report_event_failure("History gesture policy lock poisoned.");
                                    *current = Some(GestureDisposition::Cancelled);
                                    emit_progress(
                                        &app,
                                        intent,
                                        0.0,
                                        HistoryGesturePhase::Cancelled,
                                    );
                                    return glib::Propagation::Stop;
                                }
                            };
                            if gesture_policy_decision(
                                &current_policy,
                                Some(intent.direction()),
                                origin,
                            ) != GesturePolicyDecision::Allowed(intent)
                                || reversed
                            {
                                *current = Some(GestureDisposition::Cancelled);
                                emit_progress(&app, intent, 0.0, HistoryGesturePhase::Cancelled);
                                return glib::Propagation::Stop;
                            }
                            *current = Some(GestureDisposition::Tracking {
                                intent,
                                distance,
                                reversed,
                                origin,
                            });
                            let width = f64::from(widget.allocated_width()).max(1.0);
                            let progress_span = match intent {
                                HistoryGestureIntent::History { .. } => width * 0.35,
                                HistoryGestureIntent::SidebarDismissal => current_policy
                                    .sidebar
                                    .map_or(width, |sidebar| sidebar.bounds.width),
                            };
                            emit_progress(
                                &app,
                                intent,
                                (distance.abs() / progress_span).clamp(0.0, 1.0),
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
                        intent,
                        distance,
                        reversed,
                        origin,
                    }) = previous
                    {
                        let policy_allows_gesture = match policy.lock() {
                            Ok(current_policy) => {
                                gesture_policy_decision(
                                    &current_policy,
                                    Some(intent.direction()),
                                    origin,
                                ) == GesturePolicyDecision::Allowed(intent)
                            }
                            Err(_) => {
                                report_event_failure("History gesture policy lock poisoned.");
                                false
                            }
                        };
                        let completed = policy_allows_gesture
                            && !reversed
                            && direction_for_delta(distance)
                                .is_some_and(|next| next == intent.direction());
                        emit_progress(
                            &app,
                            intent,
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
                    if let Some(GestureDisposition::Tracking { intent, .. }) = previous {
                        emit_progress(&app, intent, 0.0, HistoryGesturePhase::Cancelled);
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
    use windows::core::{w, Interface, BOOL, PCSTR};
    use windows::Win32::Foundation::{HWND, LPARAM, LRESULT, WPARAM};
    use windows::Win32::Graphics::Gdi::ScreenToClient;
    use windows::Win32::System::LibraryLoader::{GetModuleHandleW, GetProcAddress};
    use windows::Win32::UI::Controls::{POINTER_TYPE_INFO, POINTER_TYPE_INFO_0};
    use windows::Win32::UI::HiDpi::GetDpiForWindow;
    use windows::Win32::UI::Input::Pointer::{
        GetPointerInfo, GetPointerType, SkipPointerFrameMessages, POINTER_FLAG_INCONTACT,
        POINTER_INFO, POINTER_TOUCH_INFO,
    };
    use windows::Win32::UI::InteractionContext::{
        CreateInteractionContext, DestroyInteractionContext,
        RegisterOutputCallbackInteractionContext, SetInteractionConfigurationInteractionContext,
        SetPropertyInteractionContext, StopInteractionContext, HINTERACTIONCONTEXT,
        INTERACTION_CONFIGURATION_FLAGS, INTERACTION_CONFIGURATION_FLAG_MANIPULATION,
        INTERACTION_CONFIGURATION_FLAG_MANIPULATION_TRANSLATION_X,
        INTERACTION_CONFIGURATION_FLAG_MANIPULATION_TRANSLATION_Y,
        INTERACTION_CONTEXT_CONFIGURATION, INTERACTION_CONTEXT_OUTPUT,
        INTERACTION_CONTEXT_PROPERTY_FILTER_POINTERS, INTERACTION_FLAG_CANCEL,
        INTERACTION_FLAG_END, INTERACTION_ID_MANIPULATION,
    };
    use windows::Win32::UI::Shell::{DefSubclassProc, RemoveWindowSubclass, SetWindowSubclass};
    use windows::Win32::UI::WindowsAndMessaging::{
        POINTER_INPUT_TYPE, PT_TOUCHPAD, WM_NCDESTROY, WM_POINTERCAPTURECHANGED, WM_POINTERDOWN,
        WM_POINTERUP, WM_POINTERUPDATE,
    };

    use super::{
        direction_for_delta, emit_progress, gesture_policy_decision, report_event_failure,
        report_setup_failure, GesturePolicyDecision, HistoryGestureIntent, HistoryGesturePhase,
        HistoryGesturePolicy,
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
        fn emit(&self, intent: HistoryGestureIntent, progress: f64, phase: HistoryGesturePhase);
    }

    struct AppHistoryGestureEventSink<R: Runtime>(AppHandle<R>);

    impl<R: Runtime> HistoryGestureEventSink for AppHistoryGestureEventSink<R> {
        fn emit(&self, intent: HistoryGestureIntent, progress: f64, phase: HistoryGesturePhase) {
            emit_progress(&self.0, intent, progress, phase);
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

    #[derive(Clone, Copy, Debug, PartialEq, Eq)]
    struct PointerIdentity {
        id: u32,
        source_device: usize,
    }

    #[derive(Clone, Copy, Debug, PartialEq, Eq)]
    struct FrameIdentity {
        source_device: usize,
        frame_id: u32,
    }

    #[derive(Clone, Copy, Debug, PartialEq, Eq)]
    enum ContextState {
        NotStarted,
        StopRequired,
        Stopped,
        Ended,
    }

    #[derive(Clone, Copy)]
    enum GestureLifecycle {
        Idle,
        Candidate {
            pointer: PointerIdentity,
            origin: (f64, f64),
        },
        Tracking {
            pointer: PointerIdentity,
            origin: (f64, f64),
            intent: HistoryGestureIntent,
        },
        PassingThrough {
            pointer: PointerIdentity,
            context: ContextState,
        },
        DrainingOwned {
            pointer: PointerIdentity,
            context: ContextState,
        },
        Retired,
    }

    #[derive(Clone, Copy, Debug, PartialEq, Eq)]
    enum EventPropagation {
        Forward,
        Consume,
    }

    #[derive(Clone, Copy)]
    struct GestureFeedback {
        intent: HistoryGestureIntent,
        progress: f64,
        phase: HistoryGesturePhase,
    }

    #[derive(Clone, Copy)]
    struct EventDecision {
        propagation: EventPropagation,
        stop_context: bool,
        final_release: bool,
        feedback: Option<GestureFeedback>,
    }

    #[derive(Clone, Copy)]
    struct CachedFrame {
        identity: FrameIdentity,
        propagation: EventPropagation,
    }

    struct GestureModel {
        lifecycle: GestureLifecycle,
        last_frame: Option<CachedFrame>,
    }

    impl Default for GestureModel {
        fn default() -> Self {
            Self {
                lifecycle: GestureLifecycle::Idle,
                last_frame: None,
            }
        }
    }

    struct GestureCallbackState {
        model: Mutex<GestureModel>,
        policy: Arc<Mutex<HistoryGesturePolicy>>,
        app: Box<dyn HistoryGestureEventSink>,
    }

    struct GestureTracker {
        interaction_context: InteractionContext,
        callback_state: Arc<GestureCallbackState>,
    }

    struct TouchpadFrame {
        pointers: Vec<POINTER_TOUCH_INFO>,
    }

    #[link(name = "user32")]
    unsafe extern "system" {
        fn GetPointerFrameTouchpadInfo(
            pointer_id: u32,
            pointer_count: *mut u32,
            touch_info: *mut POINTER_TOUCH_INFO,
        ) -> BOOL;
    }

    #[link(name = "user32")]
    extern "system" {
        fn RegisterTouchpadCapableWindow(hwnd: HWND, enable: BOOL) -> BOOL;
    }

    fn unregister_touchpad_window(hwnd: HWND) {
        if !unsafe { RegisterTouchpadCapableWindow(hwnd, BOOL::from(false)) }.as_bool() {
            report_event_failure("Unregister the main window for Precision Touchpad input failed.");
        }
    }

    fn pointer_identity(info: POINTER_INFO) -> PointerIdentity {
        PointerIdentity {
            id: info.pointerId,
            source_device: info.sourceDevice.0 as usize,
        }
    }

    fn frame_identity(info: POINTER_INFO) -> FrameIdentity {
        FrameIdentity {
            source_device: info.sourceDevice.0 as usize,
            frame_id: info.frameId,
        }
    }

    fn identity_matches(tracked: PointerIdentity, current: PointerIdentity) -> bool {
        tracked.source_device == current.source_device
            && (tracked.source_device != 0 || tracked.id == current.id)
    }

    fn gesture_progress(
        policy: &HistoryGesturePolicy,
        intent: HistoryGestureIntent,
        distance: f64,
        history_span: f64,
    ) -> f64 {
        let span = match intent {
            HistoryGestureIntent::History { .. } => history_span,
            HistoryGestureIntent::SidebarDismissal => policy
                .sidebar
                .map_or(history_span, |sidebar| sidebar.bounds.width),
        };
        (distance / span.max(1.0)).clamp(0.0, 1.0)
    }

    impl GestureModel {
        fn cached_frame(&self, identity: FrameIdentity) -> Option<EventPropagation> {
            self.last_frame
                .filter(|frame| frame.identity == identity)
                .map(|frame| frame.propagation)
        }

        fn record_frame(&mut self, identity: FrameIdentity, propagation: EventPropagation) {
            self.last_frame = Some(CachedFrame {
                identity,
                propagation,
            });
        }

        fn pointer_for_device(&self, current: PointerIdentity) -> Option<PointerIdentity> {
            match self.lifecycle {
                GestureLifecycle::Candidate { pointer, .. }
                | GestureLifecycle::Tracking { pointer, .. }
                | GestureLifecycle::PassingThrough { pointer, .. }
                | GestureLifecycle::DrainingOwned { pointer, .. }
                    if identity_matches(pointer, current) =>
                {
                    Some(pointer)
                }
                _ => None,
            }
        }

        fn is_idle(&self) -> bool {
            matches!(self.lifecycle, GestureLifecycle::Idle)
        }

        fn should_feed_context(&self, current: PointerIdentity) -> bool {
            self.pointer_for_device(current).is_some()
                && matches!(
                    self.lifecycle,
                    GestureLifecycle::Candidate { .. } | GestureLifecycle::Tracking { .. }
                )
        }

        fn stop_required(&self) -> bool {
            matches!(
                self.lifecycle,
                GestureLifecycle::PassingThrough {
                    context: ContextState::StopRequired,
                    ..
                } | GestureLifecycle::DrainingOwned {
                    context: ContextState::StopRequired,
                    ..
                }
            )
        }

        fn owns_input(&self) -> bool {
            matches!(
                self.lifecycle,
                GestureLifecycle::Tracking { .. } | GestureLifecycle::DrainingOwned { .. }
            )
        }

        fn admits_new_gesture(
            &mut self,
            pointer: PointerIdentity,
            origin: (f64, f64),
            policy: &HistoryGesturePolicy,
        ) {
            if !matches!(self.lifecycle, GestureLifecycle::Idle) {
                return;
            }
            self.lifecycle = match gesture_policy_decision(policy, None, origin) {
                GesturePolicyDecision::Denied => GestureLifecycle::PassingThrough {
                    pointer,
                    context: ContextState::NotStarted,
                },
                GesturePolicyDecision::Pending | GesturePolicyDecision::Allowed(_) => {
                    GestureLifecycle::Candidate { pointer, origin }
                }
            };
        }

        fn observe_interaction(
            &mut self,
            translation_x: f64,
            translation_y: f64,
            flags: windows::Win32::UI::InteractionContext::INTERACTION_FLAGS,
            policy: &HistoryGesturePolicy,
        ) -> Option<GestureFeedback> {
            if flags.contains(INTERACTION_FLAG_CANCEL) {
                return self.cancel_ended_interaction();
            }

            match self.lifecycle {
                GestureLifecycle::Candidate { pointer, origin } => {
                    if translation_x.abs() > translation_y.abs() {
                        let Some(direction) = direction_for_delta(translation_x) else {
                            if flags.contains(INTERACTION_FLAG_END) {
                                self.lifecycle = GestureLifecycle::PassingThrough {
                                    pointer,
                                    context: ContextState::Ended,
                                };
                            }
                            return None;
                        };
                        let GesturePolicyDecision::Allowed(intent) =
                            gesture_policy_decision(policy, Some(direction), origin)
                        else {
                            self.lifecycle = GestureLifecycle::PassingThrough {
                                pointer,
                                context: if flags.contains(INTERACTION_FLAG_END) {
                                    ContextState::Ended
                                } else {
                                    ContextState::StopRequired
                                },
                            };
                            return None;
                        };
                        self.lifecycle = GestureLifecycle::Tracking {
                            pointer,
                            origin,
                            intent,
                        };
                        let feedback = GestureFeedback {
                            intent,
                            progress: gesture_progress(policy, intent, translation_x.abs(), 160.0),
                            phase: HistoryGesturePhase::Tracking,
                        };
                        if flags.contains(INTERACTION_FLAG_END) {
                            self.lifecycle = GestureLifecycle::DrainingOwned {
                                pointer,
                                context: ContextState::Ended,
                            };
                            return Some(GestureFeedback {
                                progress: 1.0,
                                phase: HistoryGesturePhase::Completed,
                                ..feedback
                            });
                        }
                        return Some(feedback);
                    }
                    if translation_y.abs() > translation_x.abs() && translation_y != 0.0 {
                        self.lifecycle = GestureLifecycle::PassingThrough {
                            pointer,
                            context: if flags.contains(INTERACTION_FLAG_END) {
                                ContextState::Ended
                            } else {
                                ContextState::StopRequired
                            },
                        };
                    } else if flags.contains(INTERACTION_FLAG_END) {
                        self.lifecycle = GestureLifecycle::PassingThrough {
                            pointer,
                            context: ContextState::Ended,
                        };
                    }
                    None
                }
                GestureLifecycle::Tracking {
                    pointer,
                    origin,
                    intent,
                } => {
                    let displacement_matches = translation_x != 0.0
                        && direction_for_delta(translation_x)
                            .is_some_and(|next_direction| next_direction == intent.direction());
                    if !displacement_matches
                        || gesture_policy_decision(policy, Some(intent.direction()), origin)
                            != GesturePolicyDecision::Allowed(intent)
                    {
                        if flags.contains(INTERACTION_FLAG_END) {
                            return self.cancel_ended_interaction();
                        }
                        return self.abort_current_interaction().1;
                    }
                    if flags.contains(INTERACTION_FLAG_END) {
                        self.lifecycle = GestureLifecycle::DrainingOwned {
                            pointer,
                            context: ContextState::Ended,
                        };
                        return Some(GestureFeedback {
                            intent,
                            progress: 1.0,
                            phase: HistoryGesturePhase::Completed,
                        });
                    }
                    Some(GestureFeedback {
                        intent,
                        progress: gesture_progress(policy, intent, translation_x.abs(), 160.0),
                        phase: HistoryGesturePhase::Tracking,
                    })
                }
                GestureLifecycle::Idle
                | GestureLifecycle::PassingThrough { .. }
                | GestureLifecycle::DrainingOwned { .. }
                | GestureLifecycle::Retired => None,
            }
        }

        fn cancel_ended_interaction(&mut self) -> Option<GestureFeedback> {
            match self.lifecycle {
                GestureLifecycle::Candidate { pointer, .. } => {
                    self.lifecycle = GestureLifecycle::PassingThrough {
                        pointer,
                        context: ContextState::Ended,
                    };
                    None
                }
                GestureLifecycle::Tracking {
                    pointer, intent, ..
                } => {
                    self.lifecycle = GestureLifecycle::DrainingOwned {
                        pointer,
                        context: ContextState::Ended,
                    };
                    Some(GestureFeedback {
                        intent,
                        progress: 0.0,
                        phase: HistoryGesturePhase::Cancelled,
                    })
                }
                GestureLifecycle::Idle
                | GestureLifecycle::PassingThrough { .. }
                | GestureLifecycle::DrainingOwned { .. }
                | GestureLifecycle::Retired => None,
            }
        }

        fn abort_current_interaction(&mut self) -> (EventPropagation, Option<GestureFeedback>) {
            match self.lifecycle {
                GestureLifecycle::Candidate { pointer, .. } => {
                    self.lifecycle = GestureLifecycle::PassingThrough {
                        pointer,
                        context: ContextState::StopRequired,
                    };
                    (EventPropagation::Forward, None)
                }
                GestureLifecycle::Tracking {
                    pointer, intent, ..
                } => {
                    self.lifecycle = GestureLifecycle::DrainingOwned {
                        pointer,
                        context: ContextState::StopRequired,
                    };
                    (
                        EventPropagation::Consume,
                        Some(GestureFeedback {
                            intent,
                            progress: 0.0,
                            phase: HistoryGesturePhase::Cancelled,
                        }),
                    )
                }
                GestureLifecycle::PassingThrough { pointer, context } => {
                    self.lifecycle = GestureLifecycle::PassingThrough {
                        pointer,
                        context: if matches!(
                            context,
                            ContextState::NotStarted | ContextState::Ended | ContextState::Stopped
                        ) {
                            context
                        } else {
                            ContextState::StopRequired
                        },
                    };
                    (EventPropagation::Forward, None)
                }
                GestureLifecycle::DrainingOwned { pointer, context } => {
                    self.lifecycle = GestureLifecycle::DrainingOwned {
                        pointer,
                        context: if matches!(context, ContextState::Ended | ContextState::Stopped) {
                            context
                        } else {
                            ContextState::StopRequired
                        },
                    };
                    (EventPropagation::Consume, None)
                }
                GestureLifecycle::Idle | GestureLifecycle::Retired => {
                    (EventPropagation::Forward, None)
                }
            }
        }

        fn after_frame(&mut self, has_active_contacts: bool) -> EventDecision {
            let was_owned = self.owns_input();
            let feedback = if has_active_contacts {
                None
            } else {
                let (_, feedback) = self.abort_current_interaction();
                feedback
            };
            let stop_context = self.stop_required();
            if !has_active_contacts && !stop_context {
                self.finish_final_release();
            }
            EventDecision {
                propagation: if was_owned || self.owns_input() {
                    EventPropagation::Consume
                } else {
                    EventPropagation::Forward
                },
                stop_context,
                final_release: !has_active_contacts,
                feedback,
            }
        }

        fn capture_loss(&mut self) -> (bool, Option<GestureFeedback>) {
            let (_, feedback) = self.abort_current_interaction();
            (self.stop_required(), feedback)
        }

        fn finish_final_release(&mut self) {
            match self.lifecycle {
                GestureLifecycle::PassingThrough { context, .. }
                | GestureLifecycle::DrainingOwned { context, .. }
                    if context != ContextState::StopRequired =>
                {
                    self.lifecycle = GestureLifecycle::Idle;
                }
                GestureLifecycle::Idle
                | GestureLifecycle::Candidate { .. }
                | GestureLifecycle::Tracking { .. }
                | GestureLifecycle::PassingThrough { .. }
                | GestureLifecycle::DrainingOwned { .. }
                | GestureLifecycle::Retired => {}
            }
        }

        fn complete_stop(&mut self, final_release: bool) {
            match self.lifecycle {
                GestureLifecycle::PassingThrough { pointer, .. } => {
                    self.lifecycle = if final_release {
                        GestureLifecycle::Idle
                    } else {
                        GestureLifecycle::PassingThrough {
                            pointer,
                            context: ContextState::Stopped,
                        }
                    };
                }
                GestureLifecycle::DrainingOwned { pointer, .. } => {
                    self.lifecycle = if final_release {
                        GestureLifecycle::Idle
                    } else {
                        GestureLifecycle::DrainingOwned {
                            pointer,
                            context: ContextState::Stopped,
                        }
                    };
                }
                GestureLifecycle::Idle
                | GestureLifecycle::Candidate { .. }
                | GestureLifecycle::Tracking { .. }
                | GestureLifecycle::Retired => {}
            }
        }

        fn finish_capture_loss(&mut self) {
            if !matches!(self.lifecycle, GestureLifecycle::Retired) {
                self.lifecycle = GestureLifecycle::Idle;
            }
            self.last_frame = None;
        }

        fn retire(&mut self) {
            self.lifecycle = GestureLifecycle::Retired;
        }
    }

    pub(super) fn install<R: Runtime>(
        app: &AppHandle<R>,
        policy: Arc<Mutex<HistoryGesturePolicy>>,
        webview: tauri::webview::PlatformWebview,
    ) -> Result<(), String> {
        let controller = webview.controller();
        let core_webview = unsafe {
            controller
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

        let mut hwnd = HWND::default();
        unsafe {
            controller
                .ParentWindow(&mut hwnd)
                .map_err(|error| format!("Resolve native window handle failed: {error}"))?;
        }
        let interaction_context =
            InteractionContext(unsafe { CreateInteractionContext() }.map_err(|error| {
                format!("Create Windows touchpad gesture context failed: {error}")
            })?);
        unsafe {
            SetPropertyInteractionContext(
                interaction_context.0,
                INTERACTION_CONTEXT_PROPERTY_FILTER_POINTERS,
                0,
            )
            .map_err(|error| {
                format!("Disable Windows gesture pointer filtering failed: {error}")
            })?;
        }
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

        let callback_state = Arc::new(GestureCallbackState {
            model: Mutex::new(GestureModel::default()),
            app: Box::new(AppHistoryGestureEventSink(app.clone())),
            policy,
        });
        let mut tracker = Box::new(GestureTracker {
            interaction_context,
            callback_state,
        });
        let tracker_pointer = (&mut *tracker) as *mut GestureTracker;
        unsafe {
            RegisterOutputCallbackInteractionContext(
                tracker.interaction_context.0,
                Some(interaction_output),
                Some(Arc::as_ptr(&tracker.callback_state).cast()),
            )
            .map_err(|error| format!("Register Windows gesture output callback failed: {error}"))?;
        }

        if !unsafe { RegisterTouchpadCapableWindow(hwnd, BOOL::from(true)) }.as_bool() {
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
            tracker.capture_lost();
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
            tracker.capture_lost();
            return unsafe { DefSubclassProc(hwnd, message, wparam, lparam) };
        }

        if matches!(message, WM_POINTERDOWN | WM_POINTERUPDATE | WM_POINTERUP) {
            let pointer_id = (wparam.0 & 0xffff) as u32;
            if tracker.handle_pointer_message(hwnd, message, pointer_id)
                == EventPropagation::Consume
            {
                return LRESULT(0);
            }
        }
        unsafe { DefSubclassProc(hwnd, message, wparam, lparam) }
    }

    fn pointer_info(pointer_id: u32) -> Result<Option<POINTER_INFO>, String> {
        let mut pointer_type = POINTER_INPUT_TYPE::default();
        unsafe { GetPointerType(pointer_id, &mut pointer_type) }
            .map_err(|error| format!("Read native pointer type failed: {error}"))?;
        if pointer_type != PT_TOUCHPAD {
            return Ok(None);
        }
        let mut info = POINTER_INFO::default();
        unsafe { GetPointerInfo(pointer_id, &mut info) }
            .map_err(|error| format!("Read Precision Touchpad pointer failed: {error}"))?;
        Ok(Some(info))
    }

    fn touchpad_frame(pointer_id: u32) -> Result<TouchpadFrame, String> {
        let mut pointers = vec![POINTER_TOUCH_INFO::default(); MAX_POINTERS_PER_FRAME as usize];
        let mut pointer_count = MAX_POINTERS_PER_FRAME;
        if !unsafe {
            GetPointerFrameTouchpadInfo(pointer_id, &mut pointer_count, pointers.as_mut_ptr())
        }
        .as_bool()
        {
            return Err(format!(
                "Read Precision Touchpad pointer frame failed: {}",
                windows::core::Error::from_win32()
            ));
        }
        if pointer_count > MAX_POINTERS_PER_FRAME {
            return Err(
                "Precision Touchpad frame exceeded its reported pointer count.".to_string(),
            );
        }
        pointers.truncate(pointer_count as usize);
        Ok(TouchpadFrame { pointers })
    }

    fn process_pointer_frame(
        interaction_context: HINTERACTIONCONTEXT,
        pointers: &[POINTER_TOUCH_INFO],
    ) -> Result<(), String> {
        let pointer_info: Vec<POINTER_TYPE_INFO> = pointers
            .iter()
            .copied()
            .map(|touch_info| POINTER_TYPE_INFO {
                r#type: PT_TOUCHPAD,
                Anonymous: POINTER_TYPE_INFO_0 {
                    touchInfo: touch_info,
                },
            })
            .collect();
        process_pointer_frames_interaction_context2(
            interaction_context,
            u32::try_from(pointer_info.len()).map_err(|error| {
                format!("Precision Touchpad pointer count was invalid: {error}")
            })?,
            pointer_info.as_ptr(),
        )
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
        // SAFETY: GestureTracker keeps this Arc alive through Interaction
        // Context destruction, including synchronous callbacks from Stop.
        let callback_state = unsafe { &*(client_data as *const GestureCallbackState) };
        let output = unsafe { &*output };
        if output.interactionId != INTERACTION_ID_MANIPULATION {
            return;
        }
        let manipulation = unsafe { output.arguments.manipulation };
        let translation_x = f64::from(manipulation.cumulative.translationX);
        let translation_y = f64::from(manipulation.cumulative.translationY);
        let flags = output.interactionFlags;
        let policy = match callback_state.policy.lock() {
            Ok(policy) => Some(policy.clone()),
            Err(_) => None,
        };
        let feedback = match callback_state.model.lock() {
            Ok(mut model) => match policy.as_ref() {
                Some(policy) => {
                    model.observe_interaction(translation_x, translation_y, flags, policy)
                }
                None => model.abort_current_interaction().1,
            },
            Err(_) => {
                report_event_failure("History gesture state lock poisoned.");
                return;
            }
        };
        if policy.is_none() {
            report_event_failure("History gesture policy lock poisoned.");
        }
        if let Some(feedback) = feedback {
            callback_state
                .app
                .emit(feedback.intent, feedback.progress, feedback.phase);
        }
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
        fn handle_pointer_message(
            &mut self,
            hwnd: HWND,
            message: u32,
            pointer_id: u32,
        ) -> EventPropagation {
            let info = match pointer_info(pointer_id) {
                Ok(Some(info)) => info,
                Ok(None) => return EventPropagation::Forward,
                Err(error) => return self.abort_for_input_failure(error, None, false),
            };
            let pointer = pointer_identity(info);
            let frame_identity = frame_identity(info);

            match self.callback_state.model.lock() {
                Ok(model) => {
                    if let Some(propagation) = model.cached_frame(frame_identity) {
                        return propagation;
                    }
                }
                Err(_) => {
                    report_event_failure("History gesture state lock poisoned.");
                    return EventPropagation::Consume;
                }
            }

            let should_admit = match self.callback_state.model.lock() {
                Ok(model) => model.is_idle(),
                Err(_) => {
                    report_event_failure("History gesture state lock poisoned.");
                    return EventPropagation::Consume;
                }
            };
            if message == WM_POINTERDOWN && should_admit {
                let origin = match client_position(hwnd, info) {
                    Ok(origin) => origin,
                    Err(error) => {
                        report_event_failure(error);
                        return EventPropagation::Forward;
                    }
                };
                let policy = match self.callback_state.policy.lock() {
                    Ok(policy) => policy.clone(),
                    Err(_) => {
                        report_event_failure("History gesture policy lock poisoned.");
                        return EventPropagation::Forward;
                    }
                };
                match self.callback_state.model.lock() {
                    Ok(mut model) => model.admits_new_gesture(pointer, origin, &policy),
                    Err(_) => {
                        report_event_failure("History gesture state lock poisoned.");
                        return EventPropagation::Consume;
                    }
                }
            }

            let should_handle = match self.callback_state.model.lock() {
                Ok(model) => model.pointer_for_device(pointer).is_some(),
                Err(_) => {
                    report_event_failure("History gesture state lock poisoned.");
                    return EventPropagation::Consume;
                }
            };
            if !should_handle {
                return EventPropagation::Forward;
            }

            let frame = match touchpad_frame(pointer_id) {
                Ok(frame) => frame,
                Err(error) => {
                    return self.abort_for_input_failure(error, Some(frame_identity), false)
                }
            };
            let should_feed = match self.callback_state.model.lock() {
                Ok(model) => model.should_feed_context(pointer),
                Err(_) => {
                    report_event_failure("History gesture state lock poisoned.");
                    return EventPropagation::Consume;
                }
            };
            if should_feed && !frame.pointers.is_empty() {
                if let Err(error) =
                    process_pointer_frame(self.interaction_context.0, &frame.pointers)
                {
                    return self.abort_for_input_failure(error, Some(frame_identity), false);
                }
            }

            let has_active_contacts = frame.pointers.iter().any(|pointer| {
                pointer
                    .pointerInfo
                    .pointerFlags
                    .contains(POINTER_FLAG_INCONTACT)
            });
            let decision = match self.callback_state.model.lock() {
                Ok(mut model) => {
                    let decision = model.after_frame(has_active_contacts);
                    model.record_frame(frame_identity, decision.propagation);
                    decision
                }
                Err(_) => {
                    report_event_failure("History gesture state lock poisoned.");
                    return EventPropagation::Consume;
                }
            };
            self.emit_feedback(decision.feedback);
            if decision.stop_context {
                self.stop_context(decision.final_release, false);
            }
            if decision.propagation == EventPropagation::Consume {
                if let Err(error) = unsafe { SkipPointerFrameMessages(pointer_id) } {
                    report_event_failure(format!(
                        "Discard owned Precision Touchpad frame siblings failed: {error}"
                    ));
                }
            }
            decision.propagation
        }

        fn abort_for_input_failure(
            &mut self,
            error: String,
            frame_identity: Option<FrameIdentity>,
            final_release: bool,
        ) -> EventPropagation {
            report_event_failure(error);
            let (propagation, feedback, stop_context) = match self.callback_state.model.lock() {
                Ok(mut model) => {
                    let (propagation, feedback) = model.abort_current_interaction();
                    let stop_context = model.stop_required();
                    if let Some(identity) = frame_identity {
                        model.record_frame(identity, propagation);
                    }
                    (propagation, feedback, stop_context)
                }
                Err(_) => {
                    report_event_failure("History gesture state lock poisoned.");
                    return EventPropagation::Consume;
                }
            };
            self.emit_feedback(feedback);
            if stop_context {
                self.stop_context(final_release, false);
            }
            propagation
        }

        fn emit_feedback(&self, feedback: Option<GestureFeedback>) {
            if let Some(feedback) = feedback {
                self.callback_state
                    .app
                    .emit(feedback.intent, feedback.progress, feedback.phase);
            }
        }

        fn stop_context(&mut self, final_release: bool, capture_loss: bool) {
            if let Err(error) = unsafe { StopInteractionContext(self.interaction_context.0) } {
                if let Ok(mut model) = self.callback_state.model.lock() {
                    model.retire();
                    if capture_loss {
                        model.finish_capture_loss();
                    }
                }
                report_setup_failure(format!(
                    "Stop Windows touchpad gesture context failed: {error}"
                ));
                return;
            }
            match self.callback_state.model.lock() {
                Ok(mut model) => {
                    if capture_loss {
                        model.finish_capture_loss();
                    } else {
                        model.complete_stop(final_release);
                    }
                }
                Err(_) => report_event_failure("History gesture state lock poisoned."),
            }
        }

        fn capture_lost(&mut self) {
            let (stop_context, feedback) = match self.callback_state.model.lock() {
                Ok(mut model) => model.capture_loss(),
                Err(_) => {
                    report_event_failure("History gesture state lock poisoned.");
                    return;
                }
            };
            self.emit_feedback(feedback);
            if stop_context {
                self.stop_context(false, true);
            } else {
                match self.callback_state.model.lock() {
                    Ok(mut model) => model.finish_capture_loss(),
                    Err(_) => report_event_failure("History gesture state lock poisoned."),
                }
            }
        }
    }
}
