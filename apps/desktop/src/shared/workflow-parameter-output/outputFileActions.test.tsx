import { render, renderHook, screen } from "@testing-library/react";
import { expect, it, vi } from "bun:test";
import { Toaster } from "sonner";
import { createInstance } from "i18next";
import { useTranslation } from "react-i18next";
import type { ReactNode } from "react";

import { createTestServices, TestAppProviders } from "@/test-support/app-services";
import { openOutputFile } from "./outputFileActions";

const translations = createInstance();
await translations.init({ lng: "en", resources: {} });

it("copies without native requests when native file opening is unavailable", async () => {
  const services = createTestServices([]);
  const open = vi.fn(async () => undefined);
  const write = vi.fn(async () => undefined);
  const native = {
    ...services.nativeBridge,
    capabilities: { ...services.nativeBridge.capabilities, clipboard: { writeText: true, readText: false } },
    clipboard: { ...services.nativeBridge.clipboard, writeText: write },
    files: { ...services.nativeBridge.files, openDefault: open },
  };
  const path = "/tmp/a%20#?.txt";
  const { result } = renderHook(() => useTranslation(), {
    wrapper: ({ children }: { children: ReactNode }) => (
      <TestAppProviders services={services}>{children}</TestAppProviders>
    ),
  });
  render(<Toaster />);
  await openOutputFile(path, { exactPath: path }, native, result.current.t);
  expect(open).not.toHaveBeenCalled();
  expect(write).toHaveBeenCalledWith(path);
  expect(result.current.i18n.exists("app.copied")).toBe(true);
  expect(await screen.findByText(result.current.t("app.copied"))).toBeInTheDocument();
});

it("keeps an attempted open failure visible after a successful path copy", async () => {
  const services = createTestServices([]);
  const failure = new Error("OS denied opening this fixture");
  const write = vi.fn(async () => undefined);
  const native = {
    ...services.nativeBridge,
    capabilities: {
      ...services.nativeBridge.capabilities,
      files: { ...services.nativeBridge.capabilities.files, open: true },
      clipboard: { writeText: true, readText: false },
    },
    clipboard: { ...services.nativeBridge.clipboard, writeText: write },
    files: {
      ...services.nativeBridge.files,
      openDefault: vi.fn(async () => {
        throw failure;
      }),
    },
  };
  render(<Toaster />);
  await openOutputFile("/tmp/file.txt", { exactPath: "/tmp/file.txt" }, native, translations.t);
  expect(write).toHaveBeenCalledWith("/tmp/file.txt");
  expect(await screen.findByText(failure.message)).toBeInTheDocument();
});

it("reports both diagnostics when opening and copying fail", async () => {
  const services = createTestServices([]);
  const openFailure = new Error("fixture OS open failure");
  const copyFailure = new Error("fixture clipboard failure");
  const native = {
    ...services.nativeBridge,
    capabilities: {
      ...services.nativeBridge.capabilities,
      files: { ...services.nativeBridge.capabilities.files, open: true },
      clipboard: { writeText: true, readText: false },
    },
    clipboard: {
      ...services.nativeBridge.clipboard,
      writeText: vi.fn(async () => {
        throw copyFailure;
      }),
    },
    files: {
      ...services.nativeBridge.files,
      openDefault: vi.fn(async () => {
        throw openFailure;
      }),
    },
  };
  render(<Toaster />);
  await openOutputFile("/tmp/file.txt", { exactPath: "/tmp/file.txt" }, native, translations.t);
  expect(await screen.findByText(openFailure.message)).toBeInTheDocument();
  expect(await screen.findByText(copyFailure.message)).toBeInTheDocument();
});
