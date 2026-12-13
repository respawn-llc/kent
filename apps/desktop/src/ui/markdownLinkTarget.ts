import { safeExternalUrlFromParsed } from "./externalLinks";

export type MarkdownFileLinkTarget = Readonly<{ kind: "file"; path: string; fileUrl?: string }>;
export type MarkdownLinkTarget = Readonly<{ kind: "external"; url: string }> | MarkdownFileLinkTarget;

export function markdownLinkTarget(value: string | undefined): MarkdownLinkTarget | undefined {
  if (value === undefined) return undefined;
  if (value.startsWith("//")) return undefined;

  const absolutePath = value.startsWith("/");
  let url: URL;
  try {
    url = absolutePath ? new URL(value, "file:///") : new URL(value);
  } catch {
    return undefined;
  }

  const external = url.protocol === "kent:" ? url.toString() : safeExternalUrlFromParsed(url);
  if (external !== undefined) return { kind: "external", url: external };
  if (!absolutePath && !value.slice(url.protocol.length).startsWith("//")) return undefined;
  if (invalidPathCharacters(value)) return undefined;
  const target = localFileTarget(url, absolutePath);
  return target;
}

function localFileTarget(url: URL, absolutePath: boolean): MarkdownFileLinkTarget | undefined {
  try {
    const path = localFilePath(url);
    return path === undefined
      ? undefined
      : { kind: "file", path, ...(absolutePath ? {} : { fileUrl: url.href }) };
  } catch {
    return undefined;
  }
}

function localFilePath(url: URL): string | undefined {
  if (url.protocol !== "file:" || url.hostname !== "" || url.search !== "" || url.hash !== "") {
    return undefined;
  }
  const path = decodeURIComponent(url.pathname);
  return !path.startsWith("/") || path.startsWith("//") || invalidPathCharacters(path) ? undefined : path;
}

function invalidPathCharacters(value: string): boolean {
  for (const character of value) {
    const code = character.charCodeAt(0);
    if (code < 32 || code === 127 || character === "\\") return true;
  }
  return false;
}
