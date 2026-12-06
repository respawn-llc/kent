import { clearMocks, mockIPC } from "@tauri-apps/api/mocks";
import { createTauriNativeNotifications } from "@app/native-bridge";
import { afterEach, describe, expect, it } from "bun:test";

afterEach(clearMocks);

describe("desktop notification authorization", () => {
  it("reads the actual macOS authorization and requests permission when undetermined", async () => {
    let permission = "prompt";
    mockIPC((command) => {
      if (command === "attention_notification_permission_state") return permission;
      if (command === "request_attention_notification_permission") {
        permission = "granted";
        return permission;
      }
      throw new Error(`Unexpected command: ${command}`);
    });
    const notifications = createTauriNativeNotifications({ platform: "macos" });

    expect(await notifications.permissionState()).toBe("prompt");
    expect(await notifications.requestPermission()).toBe("granted");
    expect(await notifications.permissionState()).toBe("granted");
  });

  it("preserves denial and does not try to send a notification without permission", async () => {
    const commands: string[] = [];
    mockIPC((command) => {
      commands.push(command);
      if (command === "attention_notification_permission_state") return "denied";
      throw new Error(`Unexpected command: ${command}`);
    });
    const notifications = createTauriNativeNotifications({ platform: "macos" });

    expect(await notifications.permissionState()).toBe("denied");
    await expect(
      notifications.notify({
        id: "test-notification",
        title: "Test notification",
        target: { kind: "session_prompt", projectID: "project", sessionID: "session" },
      }),
    ).rejects.toThrow("Native notification permission is denied.");
    expect(commands).toEqual([
      "attention_notification_permission_state",
      "attention_notification_permission_state",
    ]);
  });
});
