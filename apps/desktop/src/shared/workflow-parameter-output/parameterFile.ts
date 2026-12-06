import { markdownLinkTarget } from "@/ui/markdown";
import type { OutputFileOpenTarget } from "./outputFileActions";

export function parameterFile(value: string): OutputFileOpenTarget | undefined {
  if (value.trim() !== value || Array.from(value).some(isControl)) return undefined;

  if (value.slice(0, 7).toLowerCase() === "file://") return parameterFileUrl(value);

  const windows = isAbsoluteDrivePath(value);
  if (!windows && !value.startsWith("~/") && !(value.startsWith("/") && !value.startsWith("//"))) {
    return undefined;
  }
  const parts = (windows ? value.replaceAll("\\", "/") : value).split("/");
  return validFilename(parts) ? { exactPath: value } : undefined;
}

function parameterFileUrl(value: string): OutputFileOpenTarget | undefined {
  if (Array.from(value).some((character) => character.trim() === "" || character === "\\")) return undefined;
  const target = markdownLinkTarget(value);
  return target?.kind === "file" && validFilename(target.path.split("/")) ? { fileUrl: value } : undefined;
}

function isAbsoluteDrivePath(value: string): boolean {
  const drive = value[0]?.toLowerCase();
  return (
    drive !== undefined &&
    drive >= "a" &&
    drive <= "z" &&
    value[1] === ":" &&
    (value[2] === "/" || value[2] === "\\")
  );
}

function validFilename(parts: string[]): boolean {
  const name = parts.at(-1) ?? "";
  const dot = name.lastIndexOf(".");
  if (dot <= 0 || dot === name.length - 1) return false;
  for (const character of name.slice(dot + 1).toLowerCase()) {
    if (!(character >= "a" && character <= "z") && !(character >= "0" && character <= "9")) return false;
  }
  // Skip implausible names before asking the OS to inspect them.
  const encoder = new TextEncoder();
  return parts.every((part) => encoder.encode(part).length <= 255);
}

function isControl(character: string): boolean {
  const code = character.charCodeAt(0);
  return code < 32 || code === 127;
}
