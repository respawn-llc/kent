import { z } from "zod";

const canonicalSessionIDSchema = z.uuidv4().refine((value) => value === value.toLowerCase());

export type SessionLinkParseResult =
  Readonly<{ kind: "valid"; sessionID: string }> | Readonly<{ kind: "invalid" }>;

export function parseSessionLink(raw: string): SessionLinkParseResult {
  let parsed: URL;
  let sessionID: string;
  try {
    parsed = new URL(raw);
    sessionID = decodeURIComponent(parsed.pathname.slice(1));
  } catch {
    return { kind: "invalid" };
  }

  if (parsed.protocol !== "kent:" || parsed.hostname.toLowerCase() !== "session") {
    return { kind: "invalid" };
  }
  const canonicalSessionID = canonicalSessionIDSchema.safeParse(sessionID);
  if (!canonicalSessionID.success) return { kind: "invalid" };
  return { kind: "valid", sessionID: canonicalSessionID.data };
}

export function formatSessionLink(sessionID: string): string {
  return `kent://session/${canonicalSessionIDSchema.parse(sessionID)}`;
}
