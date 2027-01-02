import { RegistryProvider, useAtomSet, useAtomValue } from "@effect/atom-react";
import { act, fireEvent, renderHook, screen, waitFor, within } from "@testing-library/react";
import { expect, it, vi } from "bun:test";
import type { ReactNode } from "react";
import { createInstance } from "i18next";
import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import type { SpeechSource } from "@/app-facade";
import { useTranslation } from "react-i18next";
import { createSpeechTarget } from "./insertion";
import { createSpeechRecovery, useRecoveryActions } from "./RecoveryModel";
import { useSpeechRecovery } from "./RecoveryProvider";
import { deferred } from "@/test-support/chat-runtime";
import { SpeechFailure, SpeechTransportError, type SpeechResult } from "@/api";

const appI18n = createInstance();
await appI18n.init({ lng: "en", resources: {} });

function openRecovery(
  services: ReturnType<typeof createTestServices>,
  target: ReturnType<typeof createSpeechTarget>,
) {
  const source: SpeechSource = {
    kind: "native",
    original: { path: "/temporary/voice.webm", mimeType: "audio/webm", bytes: 2000 },
    durationMs: 2000,
  };
  vi.spyOn(services.api, "speechAvailability").mockResolvedValue({
    uploadUrl: "/speech",
    maxBytes: 10000,
    maxDurationSeconds: 600,
    encodings: [{ mimeType: "audio/webm", extension: "webm" }],
  });
  const view = renderHook(() => ({ offer: useAtomSet(useSpeechRecovery().offer), t: useTranslation().t }), {
    wrapper: ({ children }: { children: ReactNode }) => (
      <TestAppProviders services={services} skipAnimations>
        {children}
      </TestAppProviders>
    ),
  });
  act(() => {
    view.result.current.offer({ source, target, error: new SpeechTransportError("upload interrupted") });
  });
  return { source, t: view.result.current.t };
}

it("explains when the speech-capable default becomes unavailable between Retry's availability check and upload", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.speech, "retry").mockResolvedValue({
    result: async () => {
      throw new SpeechFailure("unavailable", "private upload diagnostic");
    },
    cancel: async () => undefined,
  });
  const target = createSpeechTarget({ read: () => "", write: vi.fn(), editor: () => null });
  const { source, t } = openRecovery(services, target);
  const dialog = within(await screen.findByRole("dialog"));
  fireEvent.click(dialog.getByRole("button", { name: t("speech.retry") }));

  await dialog.findByText(t("speech.errors.unavailable"));
  expect(dialog.queryByText("private upload diagnostic")).toBeNull();
  expect(dialog.getByText(source.original.path)).toBeVisible();
});

it("confirms clipboard delivery in recovery after Retry when the field is gone", async () => {
  const base = createTestServices([]);
  const writeText = vi.fn(async () => undefined);
  const services = {
    ...base,
    nativeBridge: {
      ...base.nativeBridge,
      capabilities: {
        ...base.nativeBridge.capabilities,
        clipboard: { ...base.nativeBridge.capabilities.clipboard, writeText: true },
      },
      clipboard: { ...base.nativeBridge.clipboard, writeText },
    },
  };
  const discard = vi.spyOn(services.speech, "discard").mockResolvedValue();
  const text = "recovered dictation";
  vi.spyOn(services.speech, "retry").mockResolvedValue({
    result: async () => ({ kind: "transcript", text }),
    cancel: async () => undefined,
  });
  const target = createSpeechTarget({ read: () => null, write: vi.fn(), editor: () => null });
  const { source, t } = openRecovery(services, target);
  const dialog = within(await screen.findByRole("dialog"));
  fireEvent.click(dialog.getByRole("button", { name: t("speech.retry") }));

  await dialog.findByText(t("speech.copied"));
  expect(writeText).toHaveBeenCalledWith(text);
  expect(dialog.getByText(source.original.path)).toBeVisible();
  expect(discard).not.toHaveBeenCalled();
  fireEvent.click(dialog.getByRole("button", { name: t("speech.discard") }));
  await waitFor(() => {
    expect(discard).toHaveBeenCalledWith(source);
  });
});

it("Retry uploads the retained source as a new invocation and delivers to the surviving blurred draft", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api, "speechAvailability").mockResolvedValue({
    uploadUrl: "/speech",
    maxBytes: 10000,
    maxDurationSeconds: 600,
    encodings: [{ mimeType: "audio/webm", extension: "webm" }],
  });
  const source: SpeechSource = { kind: "browser", blob: new Blob(["audio"]), durationMs: 2000 };
  const upload = vi.spyOn(services.speech, "retry").mockResolvedValue({
    result: async () => ({ kind: "transcript", text: "retry text" }),
    cancel: async () => undefined,
  });
  const discard = vi.spyOn(services.speech, "discard").mockResolvedValue();
  let draft = "current";
  const target = createSpeechTarget({
    read: () => draft,
    write: (value) => {
      draft = value;
    },
    editor: () => null,
  });
  const model = createSpeechRecovery({ services, t: appI18n.t, push: vi.fn() });
  const view = renderHook(
    () => ({
      state: useAtomValue(model.state),
      actions: useRecoveryActions(model),
    }),
    { wrapper: ({ children }: { children: ReactNode }) => <RegistryProvider>{children}</RegistryProvider> },
  );
  act(() => {
    view.result.current.actions.offer({ source, target, error: new Error("failed") });
  });
  act(() => {
    view.result.current.actions.retry();
  });
  await waitFor(() => {
    expect(draft).toBe("current\n\nretry text");
  });
  expect(upload).toHaveBeenCalledWith(source, expect.objectContaining({ maxBytes: 10000 }));
  expect(discard).not.toHaveBeenCalled();
  await waitFor(() => {
    expect(view.result.current.state.entry).toBeNull();
  });
  view.unmount();
});

it("Discard waits for Retry cancellation, releases the source, and prevents late delivery", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api, "speechAvailability").mockResolvedValue({
    uploadUrl: "/speech",
    maxBytes: 10000,
    maxDurationSeconds: 600,
    encodings: [{ mimeType: "audio/webm", extension: "webm" }],
  });
  const source: SpeechSource = { kind: "browser", blob: new Blob(["audio"]), durationMs: 2000 };
  const response = deferred<SpeechResult>();
  const canceled = deferred<undefined>();
  const cancel = vi.fn(async () => canceled.promise);
  vi.spyOn(services.speech, "retry").mockResolvedValue({ result: async () => response.promise, cancel });
  const discard = vi.spyOn(services.speech, "discard").mockResolvedValue();
  let draft = "";
  const target = createSpeechTarget({
    read: () => draft,
    write: (text) => {
      draft = text;
    },
    editor: () => null,
  });
  const model = createSpeechRecovery({ services, t: appI18n.t, push: vi.fn() });
  const view = renderHook(
    () => ({
      state: useAtomValue(model.state),
      actions: useRecoveryActions(model),
    }),
    { wrapper: ({ children }: { children: ReactNode }) => <RegistryProvider>{children}</RegistryProvider> },
  );
  act(() => {
    view.result.current.actions.offer({ source, target, error: new Error("failed") });
  });
  act(() => {
    view.result.current.actions.retry();
  });
  await waitFor(() => {
    expect(services.speech.retry).toHaveBeenCalled();
  });
  act(() => {
    view.result.current.actions.discard();
  });
  await waitFor(() => {
    expect(cancel).toHaveBeenCalled();
  });
  expect(discard).not.toHaveBeenCalled();
  await act(async () => {
    canceled.resolve(undefined);
    response.resolve({ kind: "transcript", text: "late" });
  });
  await waitFor(() => {
    expect(view.result.current.state.entry).toBeNull();
  });
  expect(discard).toHaveBeenCalledWith(source);
  expect(draft).toBe("");
  view.unmount();
});

it("retains the same original after a failed Retry so the operator can try again", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api, "speechAvailability").mockResolvedValue({
    uploadUrl: "/speech",
    maxBytes: 10000,
    maxDurationSeconds: 600,
    encodings: [{ mimeType: "audio/webm", extension: "webm" }],
  });
  const source: SpeechSource = { kind: "browser", blob: new Blob(["audio"]), durationMs: 2000 };
  const failed = new Error("provider rejected");
  vi.spyOn(services.speech, "retry").mockResolvedValue({
    result: async () => {
      throw failed;
    },
    cancel: async () => undefined,
  });
  const discard = vi.spyOn(services.speech, "discard").mockResolvedValue();
  const target = createSpeechTarget({ read: () => "", write: vi.fn(), editor: () => null });
  const model = createSpeechRecovery({ services, t: appI18n.t, push: vi.fn() });
  const view = renderHook(
    () => ({
      state: useAtomValue(model.state),
      actions: useRecoveryActions(model),
    }),
    { wrapper: ({ children }: { children: ReactNode }) => <RegistryProvider>{children}</RegistryProvider> },
  );
  act(() => {
    view.result.current.actions.offer({ source, target, error: new Error("first failure") });
  });
  act(() => {
    view.result.current.actions.retry();
  });
  await waitFor(() => {
    expect(view.result.current.state.entry?.error?.cause).toBe(failed);
  });
  expect(view.result.current.state.entry?.source).toBe(source);
  expect(discard).not.toHaveBeenCalled();
  view.unmount();
});

it("retains the original after Retry succeeds even if deletion would fail", async () => {
  const services = createTestServices([]);
  vi.spyOn(services.api, "speechAvailability").mockResolvedValue({
    uploadUrl: "/speech",
    maxBytes: 10000,
    maxDurationSeconds: 600,
    encodings: [{ mimeType: "audio/webm", extension: "webm" }],
  });
  const source: SpeechSource = { kind: "browser", blob: new Blob(["audio"]), durationMs: 2000 };
  const upload = vi.spyOn(services.speech, "retry").mockResolvedValue({
    result: async () => ({ kind: "transcript", text: "once" }),
    cancel: async () => undefined,
  });
  const discard = vi.spyOn(services.speech, "discard").mockRejectedValue(new Error("delete failed"));
  let draft = "";
  const target = createSpeechTarget({
    read: () => draft,
    write: (text) => {
      draft = text;
    },
    editor: () => null,
  });
  const model = createSpeechRecovery({ services, t: appI18n.t, push: vi.fn() });
  const view = renderHook(
    () => ({
      state: useAtomValue(model.state),
      actions: useRecoveryActions(model),
    }),
    { wrapper: ({ children }: { children: ReactNode }) => <RegistryProvider>{children}</RegistryProvider> },
  );
  act(() => {
    view.result.current.actions.offer({ source, target, error: new Error("upload failed") });
  });
  act(() => {
    view.result.current.actions.retry();
  });
  await waitFor(() => {
    expect(view.result.current.state.entry).toBeNull();
  });
  await waitFor(() => {
    expect(view.result.current.state.work).toBe("idle");
  });
  expect(upload).toHaveBeenCalledTimes(1);
  expect(draft).toBe("once");
  expect(discard).not.toHaveBeenCalled();
  view.unmount();
});
