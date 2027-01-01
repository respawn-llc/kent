import { createElement } from "react";

import { useCurrentWindowChromeTitle } from "@/app-facade";

function WindowChromeTitleProbe() {
  const title = useCurrentWindowChromeTitle();
  return createElement("div", { "data-testid": "window-title" }, title ?? "");
}

export { WindowChromeTitleProbe };
