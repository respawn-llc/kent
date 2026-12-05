import { safeExternalUrl } from "./externalLinks";

export type MarkdownLinkTarget =
  | Readonly<{ kind: "external"; url: string }>
  | Readonly<{ kind: "file"; path: string; fileUrl?: string }>
  | Readonly<{ kind: "session"; url: string }>;

export function markdownLinkTarget(
  value: string | undefined,
  allowRelative = false,
): MarkdownLinkTarget | undefined {
  const external = safeExternalUrl(value);
  if (external !== undefined) return { kind: "external", url: external };
  if (value === undefined || value.startsWith("//") || invalidPathCharacters(value)) return undefined;
  if (hasSessionLinkScheme(value)) return { kind: "session", url: value };

  return localFileTarget(value, allowRelative);
}

function localFileTarget(value: string, allowRelative: boolean): MarkdownLinkTarget | undefined {
  try {
    const absolutePath = value.startsWith("/");
    if (allowRelative && !URL.canParse(value) && value !== "") {
      return localPathTarget(value);
    }
    const url = absolutePath ? new URL(value, "file:///") : new URL(value);
    if (!absolutePath && !value.slice(url.protocol.length).startsWith("//")) {
      return undefined;
    }
    return absoluteFileTarget(value, absolutePath);
  } catch {
    return undefined;
  }
}

function localPathTarget(value: string): MarkdownLinkTarget | undefined {
  const uri = new URL(value, "file:///");
  const path = decodeURIComponent(value);
  return uri.search === "" &&
    uri.hash === "" &&
    !(value.startsWith("/") && path.startsWith("//")) &&
    !invalidPathCharacters(path)
    ? { kind: "file", path }
    : undefined;
}

function absoluteFileTarget(value: string, absolutePath: boolean): MarkdownLinkTarget | undefined {
  const url = absolutePath ? new URL(value, "file:///") : new URL(value);
  if (!absolutePath && !value.slice(url.protocol.length).startsWith("//")) return undefined;
  const path = localFilePath(url);
  return path === undefined
    ? undefined
    : { kind: "file", path, ...(absolutePath ? {} : { fileUrl: url.href }) };
}

function hasSessionLinkScheme(value: string): boolean {
  // URL rejects malformed authorities before exposing their protocol, but Kent
  // candidates still need to reach the strict canonical validator.
  const colonOffset = value.indexOf(":");
  return colonOffset >= 0 && value.slice(0, colonOffset).toLowerCase() === "kent";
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
