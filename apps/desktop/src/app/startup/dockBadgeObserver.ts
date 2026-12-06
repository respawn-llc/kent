import type { NativeBridge } from "@app/native-bridge";

export function startDockBadgeObserver(nativeBridge: NativeBridge): () => void {
  void nativeBridge;
  return () => undefined;
}
