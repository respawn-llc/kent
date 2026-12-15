use super::{NotificationHandle, NotificationResponse, PendingGuard, delegate};
use futures_channel::oneshot;
use futures_lite::future::{block_on, poll_once};

fn assert_independent_delivery(
    request_id: &str,
    receiver: oneshot::Receiver<NotificationResponse>,
) {
    let response = NotificationResponse::dismissed(request_id.to_owned());
    delegate::take_response_sender(request_id)
        .expect("an unrelated request must keep its sender")
        .send(response.clone())
        .expect("the unrelated request must still accept its response");
    assert_eq!(block_on(receiver), Ok(response));
}

#[test]
fn cancelling_a_waiting_response_unregisters_only_its_request() {
    let request_id = "response-wait-cancelled";
    let other_id = "response-wait-cancelled-neighbor";
    let (other_sender, other_receiver) = oneshot::channel();
    delegate::register_response_sender(other_id.to_owned(), other_sender);

    let (sender, receiver) = oneshot::channel();
    delegate::register_response_sender(request_id.to_owned(), sender);
    let handle = NotificationHandle {
        notification_id: request_id.to_owned(),
        guard: PendingGuard::new(request_id.to_owned(), receiver),
        timeout: None,
        has_actions: false,
    };
    let mut response = Box::pin(handle.response());
    assert!(block_on(poll_once(response.as_mut())).is_none());
    drop(response);

    let cancelled_sender = delegate::take_response_sender(request_id);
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
    delegate::register_response_sender(other_id.to_owned(), other_sender);

    drop(PendingGuard::new(request_id.to_owned(), receiver));
    delegate::register_response_sender(request_id.to_owned(), sender);

    let cancelled_sender = delegate::take_response_sender(request_id);
    assert_independent_delivery(other_id, other_receiver);
    assert!(
        cancelled_sender.is_none(),
        "the delegate can retrieve a sender registered after cancellation"
    );
}
