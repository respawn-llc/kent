use gtk::{gdk::WindowState, prelude::*};
use tauri::Manager;

use super::Owner;

pub(super) fn plugin() -> tauri::plugin::TauriPlugin<tauri::Wry> {
    tauri::plugin::Builder::new("attention-window-visibility")
        .on_window_ready(|window| {
            let native_window = match window.gtk_window() {
                Ok(native_window) => native_window,
                Err(error) => {
                    let cause = error.to_string();
                    Owner::log("Watch native window visibility", &cause);
                    debug_assert!(false, "Watch native window visibility: {cause}");
                    return;
                }
            };

            let app = window.app_handle().clone();
            native_window.connect_map(move |_| Owner::window_shown(&app));

            let app = window.app_handle().clone();
            native_window.connect_window_state_event(move |_, event| {
                if event.changed_mask().contains(WindowState::ICONIFIED)
                    && !event.new_window_state().contains(WindowState::ICONIFIED)
                {
                    Owner::window_shown(&app);
                }
                gtk::glib::Propagation::Proceed
            });
        })
        .build()
}
