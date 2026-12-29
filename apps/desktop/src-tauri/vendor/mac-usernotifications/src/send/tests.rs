use super::{
    NotificationHandle, NotificationResponse, PendingGuard, ResponseRegistration, delegate,
};
use crate::response::default_action_id;
use futures_channel::oneshot;
use futures_lite::future::{block_on, poll_once};

fn assert_independent_delivery(
    request_id: &str,
    receiver: oneshot::Receiver<NotificationResponse>,
) {
    let action_id = default_action_id();
    let response =
        NotificationResponse::from_objc(request_id.to_owned(), action_id.to_owned(), None);
    delegate::take_response_sender(request_id, action_id)
        .expect("an unrelated request must keep its sender")
        .send(response.clone())
        .expect("the unrelated request must still accept its response");
    assert_eq!(block_on(receiver), Ok(response));
}

#[test]
fn an_accepted_default_action_survives_retirement_and_response_delivery() {
    let request_id = "response-accepted-before-retirement";
    let (sender, receiver) = oneshot::channel();
    let handle = NotificationHandle {
        notification_id: request_id.to_owned(),
        guard: PendingGuard::new(request_id.to_owned(), receiver),
        timeout: None,
        has_actions: true,
    };
    let registration = handle.response_registration();
    delegate::register_response_sender(request_id.to_owned(), registration.clone(), sender);
    let action = default_action_id();
    let accepted = delegate::take_response_sender(request_id, action).unwrap();

    assert!(!registration.retire_unless_default_received());
    let click = NotificationResponse::from_objc(request_id.to_owned(), action.to_owned(), None);
    accepted.send(click.clone()).unwrap();
    assert_eq!(block_on(handle.response()).unwrap(), click);
    assert!(!registration.retire_unless_default_received());
    delegate::tests::assert_request_released(request_id);
}

#[test]
fn cancelling_a_waiting_response_unregisters_only_its_request() {
    let request_id = "response-wait-cancelled";
    let other_id = "response-wait-cancelled-neighbor";
    let (other_sender, other_receiver) = oneshot::channel();
    delegate::register_response_sender(
        other_id.to_owned(),
        ResponseRegistration::new(),
        other_sender,
    );

    let (sender, receiver) = oneshot::channel();
    let guard = PendingGuard::new(request_id.to_owned(), receiver);
    delegate::register_response_sender(request_id.to_owned(), guard.registration.clone(), sender);
    let handle = NotificationHandle {
        notification_id: request_id.to_owned(),
        guard,
        timeout: None,
        has_actions: false,
    };
    let mut response = Box::pin(handle.response());
    assert!(block_on(poll_once(response.as_mut())).is_none());
    drop(response);

    delegate::tests::assert_request_released(request_id);
    let cancelled_sender = delegate::take_response_sender(request_id, default_action_id());
    assert_independent_delivery(other_id, other_receiver);
    assert!(
        cancelled_sender.is_none(),
        "the delegate can still retrieve a sender after cancellation"
    );
}

#[test]
fn worker_registration_after_guard_drop_does_not_leave_a_sender() {
    let request_id = "response-cancelled-before-registration";
    let other_id = "response-cancelled-before-registration-neighbor";
    let (sender, receiver) = oneshot::channel();
    let (other_sender, other_receiver) = oneshot::channel();
    delegate::register_response_sender(
        other_id.to_owned(),
        ResponseRegistration::new(),
        other_sender,
    );

    let guard = PendingGuard::new(request_id.to_owned(), receiver);
    let registration = guard.registration.clone();
    drop(guard);
    delegate::register_response_sender(request_id.to_owned(), registration, sender);

    delegate::tests::assert_request_released(request_id);
    let cancelled_sender = delegate::take_response_sender(request_id, default_action_id());
    assert_independent_delivery(other_id, other_receiver);
    assert!(
        cancelled_sender.is_none(),
        "the delegate can retrieve a sender registered after cancellation"
    );
}
