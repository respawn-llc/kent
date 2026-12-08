import { safeExternalUrl } from "./externalLinks";

export type MarkdownFileLinkTarget = Readonly<{ kind: "file"; path: string; fileUrl?: string }>;
export type MarkdownLinkTarget =
  | Readonly<{ kind: "external"; url: string }>
  | MarkdownFileLinkTarget
  | Readonly<{ kind: "session"; url: string }>;

export function markdownLinkTarget(value: string | undefined): MarkdownLinkTarget | undefined {
  if (value === undefined) return undefined;
  if (parsedUrl(value)?.protocol === "kent:") return { kind: "session", url: value };
  const external = safeExternalUrl(value);
  if (external !== undefined) return { kind: "external", url: external };
  if (value.startsWith("//") || invalidPathCharacters(value)) return undefined;

  return localFileTarget(value);
}

function localFileTarget(value: string): MarkdownLinkTarget | undefined {
  try {
    const absolutePath = value.startsWith("/");
    return absoluteFileTarget(value, absolutePath);
  } catch {
    return undefined;
  }
}

function parsedUrl(value: string): URL | undefined {
  try {
    return new URL(value);
  } catch {
    return undefined;
  }
}

function absoluteFileTarget(value: string, absolutePath: boolean): MarkdownFileLinkTarget | undefined {
  const url = absolutePath ? new URL(value, "file:///") : new URL(value);
  if (!absolutePath && !value.slice(url.protocol.length).startsWith("//")) return undefined;
  const path = localFilePath(url);
  return path === undefined
    ? undefined
    : { kind: "file", path, ...(absolutePath ? {} : { fileUrl: url.href }) };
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
