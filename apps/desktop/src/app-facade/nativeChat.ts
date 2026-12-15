import type { NativeBridge, NativeDialogOpenResult } from "@app/native-bridge";
import { nativeChatDialogLabel } from "@app/native-bridge";
import type { SessionChatTarget } from "./navigation";

export const nativeChatRoutePath = "/native-dialog/chat";

export async function openNativeChat(
  bridge: NativeBridge,
  target: SessionChatTarget,
): Promise<NativeDialogOpenResult> {
  return bridge.dialogs.openWindow({
    label: nativeChatDialogLabel(target.sessionID),
    route: nativeChatRoutePath,
    params: { projectID: target.projectID, sessionID: target.sessionID },
    title: target.sessionID,
    initialWidth: 960,
    initialHeight: 540,
    maximizable: true,
    resizable: true,
    chrome: "app",
  });
}
