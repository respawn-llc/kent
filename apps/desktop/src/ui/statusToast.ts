import { createElement, type MouseEvent, type ReactNode } from "react";
import { toast, type ExternalToast } from "sonner";

export type ToastTone = "neutral" | "info" | "success" | "warning" | "danger";

export type StatusNotice = Readonly<{
  id: string;
  tone: ToastTone;
  title: string;
  body?: string;
  diagnostic?: string;
  actionLabel?: string;
  onAction?: () => void;
  onClick?: () => void;
  onDismiss?: () => void;
  durationMs?: number;
  dismissible?: false;
}>;

type ToastDispatcher = (message: ReactNode, options?: ExternalToast) => string | number;

const toastByTone: Readonly<Record<ToastTone, ToastDispatcher>> = {
  danger: toast.error,
  info: toast.info,
  neutral: toast,
  success: toast.success,
  warning: toast.warning,
};

export function showStatusToast(notice: StatusNotice): void {
  toastByTone[notice.tone](toastTitle(notice), toastOptions(notice));
}

function toastOptions(notice: StatusNotice): ExternalToast {
  const action =
    notice.onClick === undefined && notice.actionLabel !== undefined && notice.onAction !== undefined
      ? { action: { label: notice.actionLabel, onClick: notice.onAction } }
      : undefined;
  const requiresAction = notice.dismissible === false && action !== undefined;
  const duration = requiresAction ? Infinity : notice.durationMs;
  const durationOption = duration !== undefined ? { duration } : {};
  const dismissOption = notice.onDismiss !== undefined ? { onDismiss: notice.onDismiss } : {};
  const description = noticeDescription(notice);
  const descriptionOption = notice.onClick !== undefined || description === null ? {} : { description };
  const options: ExternalToast = {
    ...action,
    ...descriptionOption,
    ...dismissOption,
    ...durationOption,
    closeButton: !requiresAction,
    dismissible: !requiresAction,
    id: notice.id,
  };
  return options;
}

function toastTitle(notice: StatusNotice): ReactNode {
  if (notice.onClick !== undefined) {
    return clickableNoticeTitle(notice);
  }
  return notice.title;
}

export function dismissStatusToast(id: string): void {
  toast.dismiss(id);
}

function clickableNoticeTitle(notice: StatusNotice): ReactNode {
  const body = noticeBodyText(notice);
  return createElement(
    "button",
    {
      className:
        "grid w-full min-w-0 cursor-pointer gap-[var(--space-1)] rounded-[var(--radius-s)] border-0 bg-transparent p-0 text-left text-inherit outline-none focus-visible:ring-2 focus-visible:ring-[var(--color-primary)]",
      onClick(event: MouseEvent<HTMLButtonElement>) {
        event.stopPropagation();
        notice.onClick?.();
      },
      type: "button",
    },
    createElement("span", { className: "min-w-0 truncate" }, notice.title),
    body === null
      ? null
      : createElement(
          "span",
          {
            className:
              notice.diagnostic === undefined
                ? "line-clamp-3 font-normal text-[var(--color-muted)]"
                : "block max-h-[50vh] overflow-y-auto whitespace-pre-wrap font-normal text-[var(--color-muted)]",
          },
          body,
        ),
  );
}

function noticeDescription(notice: StatusNotice): ReactNode | null {
  if (notice.diagnostic === undefined) {
    return notice.body === undefined || notice.body.length === 0 ? null : notice.body;
  }
  return createElement(
    "div",
    { className: "grid gap-[var(--space-1)]" },
    notice.body === undefined || notice.body.length === 0
      ? null
      : createElement("p", { className: "m-0" }, notice.body),
    createElement(
      "div",
      { className: "max-h-[50vh] overflow-y-auto whitespace-pre-wrap" },
      notice.diagnostic,
    ),
  );
}

function noticeBodyText(notice: StatusNotice): string | null {
  if (notice.diagnostic === undefined) {
    return notice.body === undefined || notice.body.length === 0 ? null : notice.body;
  }
  return notice.body === undefined || notice.body.length === 0
    ? notice.diagnostic
    : `${notice.body}\n${notice.diagnostic}`;
}
