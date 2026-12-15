use objc2::MainThreadMarker;
use objc2_core_services::{keySenderPIDAttr, typeAppleEvent, typeSInt32};
use objc2_foundation::{NSAppleEventDescriptor, NSAppleEventManager};

/// Inspect the current event synchronously inside AppKit's reopen callback.
pub(super) fn is_notification_reopen() -> bool {
    let Some(pid) = MainThreadMarker::new().and_then(current_apple_event_sender) else {
        return false;
    };

    let mut path = [u8::MAX; libc::PROC_PIDPATHINFO_MAXSIZE as usize];
    let Ok(capacity) = u32::try_from(path.len()) else {
        return false;
    };
    // SAFETY: path is a writable buffer of capacity bytes for this call.
    let length = unsafe { libc::proc_pidpath(pid, path.as_mut_ptr().cast(), capacity) };
    let Ok(length) = usize::try_from(length) else {
        return false;
    };
    length > 0 && path.get(length) == Some(&0) && &path[..length] == b"/usr/sbin/usernoted"
}

fn current_apple_event_sender(_: MainThreadMarker) -> Option<libc::pid_t> {
    let manager = NSAppleEventManager::sharedAppleEventManager();
    // SAFETY: currentAppleEvent on NSAppleEventManager returns a nullable +0
    // descriptor owned by AppKit. Tao invokes the Tauri reopen callback on the
    // main thread while AppKit is handling the event. After checking for nil,
    // borrow it only for these read-only accessors, which neither pump the
    // event loop nor call back into application code. The optional retained
    // descriptor is the sender attribute; the original is never retained or released here.
    unsafe {
        let current: *mut NSAppleEventDescriptor = objc2::msg_send![&*manager, currentAppleEvent];
        let current = current.as_ref()?;
        if current.descriptorType() != typeAppleEvent {
            return None;
        }
        let sender = current.attributeDescriptorForKeyword(keySenderPIDAttr)?;
        if sender.descriptorType() != typeSInt32 {
            return None;
        }
        let pid = sender.int32Value();
        (pid > 0).then_some(pid)
    }
}
