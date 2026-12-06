import type { NativeBridge } from "@app/native-bridge";

export function startDockBadgeObserver(_nativeBridge: NativeBridge): () => void {
  return () => undefined;
}
