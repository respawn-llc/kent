import { describe, expect, it } from "bun:test";

import { safeExternalUrl } from "./externalLinks";
import { markdownLinkTarget } from "./markdownLinkTarget";

describe("Markdown link targets", () => {
  it("normalizes Markdown link destinations", () => {
    const value = "/work/link/../report.txt";
    expect(markdownLinkTarget(value)).toEqual({ kind: "file", path: "/work/report.txt" });
    expect(markdownLinkTarget("/%2Fexample.com/file.ts")).toBeUndefined();
  });
  it("retains a Windows file URI for platform-native conversion", () => {
    expect(markdownLinkTarget("file:///C:/work/a%2520%23%3F.png")).toEqual({
      kind: "file",
      path: "/C:/work/a%20#?.png",
      fileUrl: "file:///C:/work/a%2520%23%3F.png",
    });
  });
  it("keeps literal filesystem names separate from URI decoding", () => {
    expect(markdownLinkTarget("file:///tmp/a%2520%23%3F.png")).toEqual({
      kind: "file",
      path: "/tmp/a%20#?.png",
      fileUrl: "file:///tmp/a%2520%23%3F.png",
    });
  });
  it.each([
    "/Users/nek/My Project/源.ts",
    "/Users/nek/My%20Project/%E6%BA%90.ts",
    "file:///Users/nek/My%20Project/%E6%BA%90.ts",
    "file://localhost/Users/nek/My%20Project/%E6%BA%90.ts",
    "FILE:///Users/nek/My%20Project/%E6%BA%90.ts",
  ])("resolves a local file destination: %s", (destination) => {
    expect(markdownLinkTarget(destination)).toEqual({
      kind: "file",
      path: "/Users/nek/My Project/源.ts",
      ...(destination.startsWith("/") ? {} : { fileUrl: new URL(destination).href }),
    });
    expect(safeExternalUrl(destination)).toBeUndefined();
  });

  it.each(["https://example.com/a?q=b#c", "http://example.com/", "mailto:nek@example.com"])(
    "preserves the external URL policy: %s",
    (url) => {
      expect(markdownLinkTarget(url)).toEqual({ kind: "external", url });
    },
  );
  it("applies external URL normalization before local-file path restrictions", () => {
    expect(markdownLinkTarget("https://example.com/a\\b")).toEqual({
      kind: "external",
      url: "https://example.com/a/b",
    });
  });

  it.each(["kent://session/7cb6142f-40ee-4a68-a65c-dc8f0ca1e78f", "kent://session/not-a-uuid"])(
    "keeps Session links as in-app candidates: %s",
    (url) => {
      expect(markdownLinkTarget(url)).toEqual({ kind: "session", url });
      expect(safeExternalUrl(url)).toBeUndefined();
    },
  );

  it.each([
    undefined,
    "",
    "relative/file.ts",
    "../file.ts",
    "#line-1",
    "//example.com/file.ts",
    "//localhost/file.ts",
    "file://example.com/file.ts",
    "file://user:password@localhost/file.ts",
    "file://localhost:8080/file.ts",
    "file:relative.ts",
    "file:/Users/nek/file.ts",
    "file:////example.com/file.ts",
    "file:///Users/nek/file.ts#L20",
    "file:///Users/nek/file.ts?line=20",
    "file:///Users/nek/%",
    "file:///Users/nek/%FF.ts",
    "file:///Users/nek/%00.ts",
    "file:///Users/nek/%5C.ts",
    "file:///tmp/example\\report.txt",
    "/%2Fexample.com/file.ts",
    "/Users/nek/\nfile.ts",
    "/Users/nek/\\file.ts",
    "javascript:alert(1)",
    "data:text/html,unsafe",
    "ftp://example.com/file.ts",
    "smb://example.com/file.ts",
  ])("rejects unsupported or malformed destinations: %s", (destination) => {
    expect(markdownLinkTarget(destination)).toBeUndefined();
  });
});
