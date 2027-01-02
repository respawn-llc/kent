//! [`UNUserNotificationCenterDelegate`] implementation:
//! receives user responses and controls foreground presentation.
//!
//! `NotificationDelegate` is a single Objective-C object that lives for the whole process lifetime.
//! It's installed on `UNUserNotificationCenter` once at worker startup via [`install`].
//!
//! **Foreground presentation:** macOS silently drops notifications when the app is in the foreground unless the delegate implements `willPresentNotification`.
//!  This delegate returns `.banner | .sound` so foreground and background notifications look the same.
//!
//! **Response handling:** callers register a `oneshot::Sender<NotificationResponse>` keyed by request identifier via [`register_response_sender`].
//! When macOS fires `didReceiveNotificationResponse`, the delegate looks up and fires that sender.
//!
//! Senders for notifications the user never touched are dropped when the app exits.
//! The receiver resolves to `Err(Canceled)`, which callers treat as a cancelled state.
//!
//! [`UNUserNotificationCenterDelegate`]: https://developer.apple.com/documentation/usernotifications/unusernotificationcenterdelegate

use std::{
    collections::HashMap,
    sync::{Arc, Mutex, OnceLock},
};

use futures_channel::oneshot;
use objc2::{AnyThread, define_class, rc::Retained, runtime::AnyObject};
use objc2_foundation::{NSObject, NSObjectProtocol};
use objc2_user_notifications::{
    UNNotification, UNNotificationPresentationOptions, UNNotificationResponse,
    UNTextInputNotificationResponse, UNUserNotificationCenter, UNUserNotificationCenterDelegate,
};

use crate::response::{NotificationResponse, default_action_id};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum RegistrationState {
    Waiting,
    DefaultReceived,
    Retired,
}

/// A single notification request's response registration.
#[derive(Clone, Debug)]
pub struct ResponseRegistration(Arc<Mutex<RegistrationState>>);

impl ResponseRegistration {
    pub(crate) fn new() -> Self {
        Self(Arc::new(Mutex::new(RegistrationState::Waiting)))
    }

    fn transition_from_waiting(&self, next: RegistrationState) -> RegistrationState {
        let mut state = self.0.lock().expect("response registration poisoned");
        let previous = *state;
        if previous == RegistrationState::Waiting {
            *state = next;
        }
        previous
    }

    pub(crate) fn retire_waiting(&self) -> RegistrationState {
        self.transition_from_waiting(RegistrationState::Retired)
    }

    /// Retire a waiting registration and return whether removal can proceed.
    ///
    /// A default action already accepted by the delegate takes precedence over
    /// this retirement, even after the response future has consumed it.
    pub fn retire_unless_default_received(&self) -> bool {
        self.retire_waiting() != RegistrationState::DefaultReceived
    }
}

struct PendingResponse {
    registration: ResponseRegistration,
    tx: oneshot::Sender<NotificationResponse>,
}

fn pending() -> &'static Mutex<HashMap<String, PendingResponse>> {
    static PENDING: OnceLock<Mutex<HashMap<String, PendingResponse>>> = OnceLock::new();
    PENDING.get_or_init(|| Mutex::new(HashMap::new()))
}

pub(crate) fn register_response_sender(
    request_id: String,
    registration: ResponseRegistration,
    tx: oneshot::Sender<NotificationResponse>,
) {
    let replaced = {
        let mut pending = pending().lock().expect("pending map poisoned");
        if tx.is_canceled() {
            return;
        }
        pending.insert(request_id, PendingResponse { registration, tx })
    };
    drop(replaced);
}

pub(crate) fn take_response_sender(
    request_id: &str,
    action_identifier: &str,
) -> Option<oneshot::Sender<NotificationResponse>> {
    let next = if action_identifier == default_action_id() {
        RegistrationState::DefaultReceived
    } else {
        RegistrationState::Retired
    };
    let mut pending = pending().lock().expect("pending map poisoned");
    let entry = pending.get(request_id)?;
    if entry.tx.is_canceled() {
        return None;
    }
    if entry.registration.transition_from_waiting(next) == RegistrationState::Waiting {
        pending.remove(request_id).map(|entry| entry.tx)
    } else {
        None
    }
}

pub(crate) fn deregister_response_sender(request_id: &str, registration: &ResponseRegistration) {
    let removed = {
        let mut pending = pending().lock().expect("pending map poisoned");
        if pending
            .get(request_id)
            .is_some_and(|entry| Arc::ptr_eq(&entry.registration.0, &registration.0))
        {
            pending.remove(request_id)
        } else {
            None
        }
    };
    if removed.is_some() {
        log::debug!("deregistered pending sender for {request_id:?}");
    }
}

define_class!(
    #[unsafe(super(NSObject))]
    #[name = "MacUserNotificationsDelegate"]
    pub struct NotificationDelegate;

    unsafe impl NSObjectProtocol for NotificationDelegate {}

    unsafe impl UNUserNotificationCenterDelegate for NotificationDelegate {
        /// Called by macOS just before a notification is displayed while the
        /// app is in the foreground.
        ///
        /// Without this method macOS silently discards the notification banner
        /// and sound. We return `Banner | Sound` so foreground notifications
        /// behave identically to background ones.
        #[unsafe(method(userNotificationCenter:willPresentNotification:withCompletionHandler:))]
        fn will_present_notification(
            &self,
            _center: &UNUserNotificationCenter,
            notification: &UNNotification,
            completion_handler: &block2::DynBlock<dyn Fn(UNNotificationPresentationOptions)>,
        ) {
            let request_id = notification.request().identifier().to_string();
            log::debug!("willPresentNotification request_id={request_id:?}");

            completion_handler.call((UNNotificationPresentationOptions::Banner
                | UNNotificationPresentationOptions::Sound,));
        }

        #[unsafe(method(userNotificationCenter:didReceiveNotificationResponse:withCompletionHandler:))]
        fn did_receive_response(
            &self,
            _center: &UNUserNotificationCenter,
            response: &UNNotificationResponse,
            completion_handler: &block2::DynBlock<dyn Fn()>,
        ) {
            let request_id = response.notification().request().identifier().to_string();
            let action_id = response.actionIdentifier().to_string();
            let sender = take_response_sender(&request_id, &action_id);

            log::debug!(
                "didReceiveNotificationResponse \
                 request_id={request_id:?} action={action_id:?}"
            );

            let reply_text: Option<String> = {
                let any: &AnyObject = response.as_ref();
                any.downcast_ref::<UNTextInputNotificationResponse>()
                    .map(|tr| tr.userText().to_string())
            };
            if let Some(ref text) = reply_text {
                log::debug!("reply text = {text:?}");
            }

            if let Some(tx) = sender {
                let resp =
                    NotificationResponse::from_objc(request_id.clone(), action_id, reply_text);
                if tx.send(resp).is_err() {
                    log::warn!(
                        "receiver for request {request_id:?} \
                         was already dropped"
                    );
                }
            } else {
                log::debug!("no live response registration for request {request_id:?}");
            }

            completion_handler.call(());
        }
    }
);

impl NotificationDelegate {
    fn new() -> Retained<Self> {
        let this = Self::alloc().set_ivars(());
        unsafe { objc2::msg_send![super(this), init] }
    }
}

pub(crate) fn install() {
    static DELEGATE: OnceLock<Retained<NotificationDelegate>> = OnceLock::new();
    DELEGATE.get_or_init(|| {
        log::debug!("installing NotificationDelegate");
        let delegate = NotificationDelegate::new();
        let center = UNUserNotificationCenter::currentNotificationCenter();
        center.setDelegate(Some(objc2::runtime::ProtocolObject::from_ref(&*delegate)));
        delegate
    });
}

#[cfg(test)]
pub(crate) mod tests {
    pub(crate) fn assert_request_released(request_id: &str) {
        // The delegate refuses cancelled responses even if their registrations leak.
        assert!(
            !super::pending()
                .lock()
                .expect("pending lock")
                .contains_key(request_id),
            "registration for {request_id} was not released"
        );
    }
}
