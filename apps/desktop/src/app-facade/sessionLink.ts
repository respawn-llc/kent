import { z } from "zod";

const canonicalSessionIDSchema = z.uuidv4().refine((value) => value === value.toLowerCase());

export type SessionLinkParseResult =
  Readonly<{ kind: "valid"; sessionID: string }> | Readonly<{ kind: "invalid" }>;

export function parseSessionLink(raw: string): SessionLinkParseResult {
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    return { kind: "invalid" };
  }

  const sessionID = parsed.pathname.startsWith("/") ? parsed.pathname.slice(1) : parsed.pathname;
  const canonicalSessionID = canonicalSessionIDSchema.safeParse(sessionID);
  if (
    !isSessionLinkAuthority(parsed) ||
    !canonicalSessionID.success ||
    !isCanonicalSessionLink(raw, parsed, canonicalSessionID.data)
  ) {
    return { kind: "invalid" };
  }
  return { kind: "valid", sessionID: canonicalSessionID.data };
}

function isSessionLinkAuthority(parsed: URL): boolean {
  return (
    parsed.protocol === "kent:" &&
    parsed.host === "session" &&
    parsed.username === "" &&
    parsed.password === "" &&
    parsed.port === "" &&
    parsed.search === "" &&
    parsed.hash === ""
  );
}

function isCanonicalSessionLink(raw: string, parsed: URL, sessionID: string): boolean {
  return raw === formatSessionLink(sessionID) && parsed.pathname === `/${sessionID}`;
}

export function formatSessionLink(sessionID: string): string {
  return `kent://session/${canonicalSessionIDSchema.parse(sessionID)}`;
}
