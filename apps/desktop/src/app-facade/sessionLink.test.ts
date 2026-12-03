import { expect, it } from "bun:test";

import { formatSessionLink, parseSessionLink } from "./sessionLink";

const sessionID = "7fd3bc93-f11c-4814-87d0-b60f10e6dd5c";
const sessionLink = `kent://session/${sessionID}`;

it("decodes a canonical Session link to the Session UUID and formats it unchanged", () => {
  expect(parseSessionLink(sessionLink)).toEqual({ kind: "valid", sessionID });
  expect(formatSessionLink(sessionID)).toBe(sessionLink);
});

it("accepts parser-normalized Session links only at the OS boundary", () => {
  const normalized = `KENT://session/${sessionID}`;

  expect(parseSessionLink(normalized)).toEqual({ kind: "invalid" });
  expect(parseSessionLink(normalized, "normalized_os")).toEqual({ kind: "valid", sessionID });
});

it.each([
  `kent://session/${sessionID}/`,
  `kent://session/${sessionID}/extra`,
  `kent://session/${sessionID}?x=1`,
  `kent://session/${sessionID}?`,
  `kent://session/${sessionID}#section`,
  `kent://session/${sessionID}#`,
  `kent://user@session/${sessionID}`,
  `kent://session:443/${sessionID}`,
  `kent://SESSION/${sessionID}`,
  `kent://session/%37fd3bc93-f11c-4814-87d0-b60f10e6dd5c`,
  `kent://session/${sessionID}%2Fextra`,
  "kent://session/not-a-uuid",
])("rejects a non-canonical Session link: %s", (input) => {
  expect(parseSessionLink(input)).toEqual({ kind: "invalid" });
});
