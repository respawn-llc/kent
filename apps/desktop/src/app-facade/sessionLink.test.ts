import { expect, it } from "bun:test";

import { formatSessionLink, parseSessionLink } from "./sessionLink";

const sessionID = "7fd3bc93-f11c-4814-87d0-b60f10e6dd5c";
const sessionLink = `kent://session/${sessionID}`;

it("decodes a canonical Session link to the Session UUID and formats it unchanged", () => {
  expect(parseSessionLink(sessionLink)).toEqual({ kind: "valid", sessionID });
  expect(formatSessionLink(sessionID)).toBe(sessionLink);
});

it("accepts Session links using the URL parser's case-insensitive scheme", () => {
  expect(parseSessionLink(`KENT://session/${sessionID}`)).toEqual({ kind: "valid", sessionID });
});

it.each([
  `kent://SESSION/${sessionID}?source=dashboard#chat`,
  `kent://user@session:443/${sessionID}?source=dashboard#chat`,
  `kent://session/%37${sessionID.slice(1)}`,
  `kent://session/extra/../${sessionID}`,
  `kent://session/%2e%2e/${sessionID}`,
])("resolves the Session ID from ordinary URL parts: %s", (input) => {
  expect(parseSessionLink(input)).toEqual({ kind: "valid", sessionID });
});

it.each([
  `kent://session/${sessionID}/extra`,
  `https://session/${sessionID}`,
  `kent://project/${sessionID}`,
  "kent://session/",
  `kent://session/${sessionID}%2Fextra`,
  "kent://session/not-a-uuid",
])("rejects a link that cannot identify a Session: %s", (input) => {
  expect(parseSessionLink(input)).toEqual({ kind: "invalid" });
});
