import { createAutoNativeBridge } from "@app/native-bridge";
import { startDockBadgeObserver } from "./dockBadgeObserver";

if (
  new URLSearchParams(window.location.search).has("dockBadgeObserver") &&
  (await createAutoNativeBridge().app.resolvePlatform()) === "macos"
) {
  const dispose = startDockBadgeObserver(createAutoNativeBridge("macos"));
  window.addEventListener("pagehide", dispose, { once: true });
} else {
  const { mountApp } = await import("./mountApp");
  await mountApp();
}
