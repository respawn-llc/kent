import { useCurrentWindowChromeAction } from "@/app-facade";

export const chromeID = "mounted-chat-chrome";

export function ChromeSurface() {
  return <div data-testid={chromeID}>{useCurrentWindowChromeAction()}</div>;
}
