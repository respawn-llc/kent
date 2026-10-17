use std::fmt::Display;

use tauri::{AppHandle, Manager, Runtime};

pub fn enable_for_main_window<R: Runtime>(app: &AppHandle<R>) {
    let Some(window) = app.get_webview_window("main") else {
        report_failure("The main webview window was not found.");
        return;
    };

    if let Err(error) = window.with_webview(move |webview| {
        if let Err(error) = enable_for_webview(webview) {
            report_failure(error);
        }
    }) {
        report_failure(format!("Schedule native gesture setup failed: {error}"));
    }
}

#[cfg(target_os = "macos")]
fn enable_for_webview(webview: tauri::webview::PlatformWebview) -> Result<(), String> {
    let native_webview = unsafe { &*webview.inner().cast::<objc2_web_kit::WKWebView>() };
    unsafe {
        native_webview.setAllowsBackForwardNavigationGestures(true);
    }
    Ok(())
}

#[cfg(windows)]
fn enable_for_webview(webview: tauri::webview::PlatformWebview) -> Result<(), String> {
    use webview2_com::Microsoft::Web::WebView2::Win32::ICoreWebView2Settings6;
    use windows::core::Interface;

    unsafe {
        let core_webview = webview
            .controller()
            .CoreWebView2()
            .map_err(|error| format!("Resolve WebView2 instance failed: {error}"))?;
        let settings = core_webview
            .Settings()
            .map_err(|error| format!("Resolve WebView2 settings failed: {error}"))?;
        let settings = settings
            .cast::<ICoreWebView2Settings6>()
            .map_err(|error| format!("Resolve WebView2 swipe settings failed: {error}"))?;
        settings
            .SetIsSwipeNavigationEnabled(true)
            .map_err(|error| format!("Enable WebView2 swipe navigation failed: {error}"))
    }
}

#[cfg(target_os = "linux")]
fn enable_for_webview(webview: tauri::webview::PlatformWebview) -> Result<(), String> {
    use webkit2gtk::{SettingsExt, WebViewExt};

    let settings = webview
        .inner()
        .settings()
        .ok_or_else(|| "Resolve WebKitGTK settings failed.".to_string())?;
    settings.set_enable_back_forward_navigation_gestures(true);
    Ok(())
}

fn report_failure(error: impl Display) {
    let diagnostic = format!("Enable native Back/Forward gestures failed: {error}");

    #[cfg(debug_assertions)]
    panic!("{diagnostic}");

    #[cfg(not(debug_assertions))]
    if let Err(log_error) = crate::append_gui_log(diagnostic.clone()) {
        eprintln!("{diagnostic}; writing the desktop log failed: {log_error}");
    }
}
