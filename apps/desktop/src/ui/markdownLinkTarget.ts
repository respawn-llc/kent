import { safeExternalUrl } from "./externalLinks";

export type MarkdownFileLinkTarget = Readonly<{ kind: "file"; path: string; fileUrl?: string }>;
export type MarkdownLinkTarget =
  | Readonly<{ kind: "external"; url: string }>
  | MarkdownFileLinkTarget
  | Readonly<{ kind: "session"; url: string }>;

export function markdownLinkTarget(value: string | undefined): MarkdownLinkTarget | undefined {
  if (value === undefined) return undefined;
  const scheme = parseUriScheme(value);
  if (scheme?.value === "kent") return { kind: "session", url: value };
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

type UriScheme = Readonly<{ value: string }>;

// Scheme parsing stays independent of URI authority validation so malformed Kent candidates reach the strict validator.
function parseUriScheme(value: string): UriScheme | undefined {
  const destination = value.trimStart();
  const firstCode = destination.charCodeAt(0);
  if (!isAsciiLetter(firstCode)) return undefined;

  const characters = [String.fromCharCode(firstCode)];
  for (let index = 1; index < destination.length; index += 1) {
    const code = destination.charCodeAt(index);
    if (code === 58) return { value: characters.join("").toLowerCase() };
    if (!isUriSchemeCode(code)) return undefined;
    characters.push(String.fromCharCode(code));
  }
  return undefined;
}

function isUriSchemeCode(code: number): boolean {
  return isAsciiLetter(code) || (code >= 48 && code <= 57) || code === 43 || code === 45 || code === 46;
}

function isAsciiLetter(code: number): boolean {
  return (code >= 65 && code <= 90) || (code >= 97 && code <= 122);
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
