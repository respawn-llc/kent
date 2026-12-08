import { safeExternalUrlFromParsed } from "./externalLinks";

export type MarkdownFileLinkTarget = Readonly<{ kind: "file"; path: string; fileUrl?: string }>;
export type MarkdownLinkTarget =
  | Readonly<{ kind: "external"; url: string }>
  | MarkdownFileLinkTarget
  | Readonly<{ kind: "session"; url: string }>;

export function markdownLinkTarget(value: string | undefined): MarkdownLinkTarget | undefined {
  if (value === undefined) return undefined;
  if (markdownUrlScheme(value) === "kent") return { kind: "session", url: value };
  if (value.startsWith("//")) return undefined;

  const absolutePath = value.startsWith("/");
  let url: URL;
  try {
    url = absolutePath ? new URL(value, "file:///") : new URL(value);
  } catch {
    return undefined;
  }

  const external = safeExternalUrlFromParsed(url);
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

export function markdownUrlScheme(value: string): string | undefined {
  const firstCode = value.charCodeAt(0);
  if (!isAsciiLetter(firstCode)) return undefined;

  let scheme = String.fromCharCode(firstCode).toLowerCase();
  for (let index = 1; index < value.length; index += 1) {
    const code = value.charCodeAt(index);
    if (code === 58) return scheme;
    if (!isUriSchemeCode(code)) return undefined;
    scheme += String.fromCharCode(code).toLowerCase();
  }
  return undefined;
}

function isUriSchemeCode(code: number): boolean {
  return isAsciiLetter(code) || (code >= 48 && code <= 57) || code === 43 || code === 45 || code === 46;
}

function isAsciiLetter(code: number): boolean {
  return (code >= 65 && code <= 90) || (code >= 97 && code <= 122);
}
