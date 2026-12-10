import { afterEach, beforeEach, describe, expect, it, vi } from "bun:test";
import { createBrowserNativeBridge, createTauriNativeBridge, type NativeContext } from "@app/native-bridge";
import {
  installMockWebSocket,
  MockWebSocket,
  mockRpcWebSockets as sockets,
  setupMockSocket,
  ackHandshake,
  replyAttentionCount as count,
  failAttentionCount as failCount,
} from "@/test-support/api";
import { deferred } from "@/test-support/chat-runtime";
import { startDockBadgeObserver } from "./dockBadgeObserver";
import { setImmediate } from "node:timers/promises";

const serverA = "ws://127.0.0.1:53082/rpc";
const serverB = "ws://127.0.0.1:53083/rpc";

// Let asynchronous context, handshake and response handling settle without
// moving the fake polling clock.
async function settle(): Promise<void> {
  await setImmediate();
}

async function advance(milliseconds: number): Promise<void> {
  vi.advanceTimersByTime(milliseconds);
  await settle();
}

function macBridge() {
  // The fixture's Settings boundary distinguishes a saved address from the
  // active address. The real native transition/clear is tested on macOS (S).
  const fixture = createBrowserNativeBridge({ serverEndpoint: serverA });
  const native = createTauriNativeBridge("macos");
  const applyDockBadge = vi
    .fn<(address: string, count: number) => Promise<void>>()
    .mockResolvedValue(undefined);
  const notify = vi.fn<() => Promise<void>>().mockResolvedValue(undefined);
  const resolveContext = vi.fn(async (): Promise<NativeContext> => {
    const { activeAddress } = await fixture.settings.read();
    if (activeAddress === null) throw new Error("No active server");
    return { serverEndpoint: activeAddress, platform: "macos", homePath: "/tmp" };
  });
  return {
    bridge: {
      ...native,
      settings: fixture.settings,
      notifications: { ...fixture.notifications, notify },
      logging: fixture.logging,
      app: { ...native.app, applyDockBadge, resolveContext },
    },
    applyDockBadge,
    resolveContext,
    notify,
  };
}

async function openPeer(index: number, endpoint: string): Promise<MockWebSocket> {
  await settle();
  const peer = sockets[index];
  expect(peer?.url).toBe(endpoint); // RED: inert observer never initiates a read.
  if (peer === undefined) throw new Error("Expected count connection");
  await setupMockSocket(peer);
  expect(peer.sent).toHaveLength(2); // One handshake, one CountTasks.
  return peer;
}

describe("macOS Dock badge startup observer", () => {
  let restorePeer: () => void;
  let dispose: (() => void) | undefined;

  beforeEach(() => {
    restorePeer = installMockWebSocket();
    vi.useFakeTimers();
  });

  afterEach(async () => {
    dispose?.();
    dispose = undefined;
    for (const socket of sockets) socket.close();
    await settle();
    vi.useRealTimers();
    restorePeer();
  });

  it("starts immediately, preserves the last success on failure, and clears on a successful zero", async () => {
    const { bridge, applyDockBadge, notify } = macBridge();
    dispose = startDockBadgeObserver(bridge);
    const peer = await openPeer(0, serverA);
    count(peer, 1, 2);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 2]]);
    await advance(4_999);
    expect(peer.sent).toHaveLength(2);
    await advance(1);
    expect(peer.sent).toHaveLength(3);
    failCount(peer, 2);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 2]]);
    expect(notify).not.toHaveBeenCalled();
    await advance(5_000);
    count(peer, 3, 1);
    await settle();
    await advance(5_000);
    count(peer, 4, 0);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([
      [serverA, 2],
      [serverA, 1],
      [serverA, 0],
    ]);
    expect(sockets).toHaveLength(1);
  });

  it("keeps the first failed check absent and samples again only on the clock, not on focus or connectivity", async () => {
    const { bridge, applyDockBadge, notify } = macBridge();
    dispose = startDockBadgeObserver(bridge);
    const peer = await openPeer(0, serverA);
    failCount(peer, 1);
    peer.close();
    await settle();
    expect(applyDockBadge).not.toHaveBeenCalled();
    expect(notify).not.toHaveBeenCalled();
    window.dispatchEvent(new Event("focus"));
    window.dispatchEvent(new Event("online"));
    document.dispatchEvent(new Event("visibilitychange"));
    await advance(4_999);
    expect(sockets).toHaveLength(1);
    await advance(1);
    const next = await openPeer(1, serverA);
    count(next, 1, 1);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 1]]);
  });

  it("does not wait for slow requests and does not let an older success replace a newer success", async () => {
    const { bridge, applyDockBadge } = macBridge();
    dispose = startDockBadgeObserver(bridge);
    const peer = await openPeer(0, serverA);
    await advance(5_000);
    expect(peer.sent).toHaveLength(3);
    await advance(5_000);
    expect(peer.sent).toHaveLength(4);
    count(peer, 3, 2);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 2]]);
    count(peer, 2, 1);
    count(peer, 1, 9);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 2]]);
    await advance(5_000);
    expect(peer.sent).toHaveLength(5);
    count(peer, 4, 0);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([
      [serverA, 2],
      [serverA, 0],
    ]);
    expect(sockets).toHaveLength(1);
  });

  it("does not burst queued counts after a delayed handshake and continues polling while counts are pending", async () => {
    const { bridge, resolveContext, applyDockBadge } = macBridge();
    dispose = startDockBadgeObserver(bridge);
    await settle();
    const peer = sockets[0];
    expect(peer?.url).toBe(serverA);
    if (peer === undefined) throw new Error("Expected count connection");
    peer.open();
    await settle();
    expect(peer.sent).toHaveLength(1);
    expect(resolveContext).toHaveBeenCalledTimes(1);

    await advance(5_000);
    expect(resolveContext).toHaveBeenCalledTimes(2);
    expect(peer.sent).toHaveLength(1);
    await advance(5_000);
    expect(resolveContext).toHaveBeenCalledTimes(3);
    expect(peer.sent).toHaveLength(1);
    expect(sockets).toHaveLength(1);
    expect(applyDockBadge).not.toHaveBeenCalled();

    // Release the handshake between scheduled ticks. Only the original
    // attempt may send a count now, not the two intervening attempts.
    await advance(1_000);
    ackHandshake(peer);
    await settle();
    expect(peer.sent).toHaveLength(2);
    await advance(3_999);
    expect(peer.sent).toHaveLength(2);
    await advance(1);
    expect(resolveContext).toHaveBeenCalledTimes(4);
    expect(peer.sent).toHaveLength(3);
    await advance(5_000);
    expect(resolveContext).toHaveBeenCalledTimes(5);
    expect(peer.sent).toHaveLength(4);
    expect(sockets).toHaveLength(1);
    expect(applyDockBadge).not.toHaveBeenCalled();

    // No count has answered yet. The latest response wins even if the
    // original and intervening requests complete afterward.
    count(peer, 3, 2);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 2]]);
    count(peer, 1, 9);
    count(peer, 2, 1);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 2]]);
  });

  it("does not guess an endpoint after context failure and checks again only on the clock", async () => {
    const { bridge, resolveContext, applyDockBadge, notify } = macBridge();
    resolveContext.mockRejectedValueOnce(new Error("Active endpoint unavailable"));
    dispose = startDockBadgeObserver(bridge);
    await settle();
    expect(resolveContext).toHaveBeenCalledTimes(1);
    expect(sockets).toHaveLength(0);
    expect(applyDockBadge).not.toHaveBeenCalled();
    await advance(4_999);
    expect(resolveContext).toHaveBeenCalledTimes(1);
    await advance(1);
    const peer = await openPeer(0, serverA);
    count(peer, 1, 3);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 3]]);
    expect(notify).not.toHaveBeenCalled();
  });

  it("can present the next scheduled success after a native write fails", async () => {
    const { bridge, applyDockBadge, notify } = macBridge();
    applyDockBadge.mockRejectedValueOnce(new Error("Dock write failed"));
    dispose = startDockBadgeObserver(bridge);
    const peer = await openPeer(0, serverA);
    count(peer, 1, 2);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 2]]);
    expect(notify).not.toHaveBeenCalled();
    await advance(4_999);
    expect(peer.sent).toHaveLength(2);
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 2]]);
    await advance(1);
    count(peer, 2, 2);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([
      [serverA, 2],
      [serverA, 2],
    ]);
  });

  it("keeps a restart-only save on the active server and rebinds on the next check after activation", async () => {
    const { bridge, applyDockBadge } = macBridge();
    dispose = startDockBadgeObserver(bridge);
    const peer = await openPeer(0, serverA);
    count(peer, 1, 2);
    await settle();
    await bridge.settings.connect(serverB, "restart");
    expect(await bridge.settings.read()).toMatchObject({
      saved: { serverAddress: serverB },
      activeAddress: serverA,
    });
    await advance(5_000);
    expect(sockets).toHaveLength(1);
    expect(peer.sent).toHaveLength(3);
    count(peer, 2, 3);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([
      [serverA, 2],
      [serverA, 3],
    ]);

    await advance(5_000); // Hold two A requests across selection.
    expect(peer.sent).toHaveLength(4);
    await advance(5_000);
    expect(peer.sent).toHaveLength(5);
    await bridge.settings.connect(serverB, "mainStartup");
    expect(await bridge.settings.read()).toMatchObject({ activeAddress: serverB });
    // A reply that arrives before the next sampled context may reach the
    // native tagged boundary. The actual native stale-write guard is in S.
    count(peer, 3, 99);
    await settle();
    expect(applyDockBadge.mock.calls.every(([source]) => source === serverA)).toBe(true);
    await advance(5_000);
    const next = await openPeer(1, serverB);
    expect(peer.readyState).toBe(MockWebSocket.CLOSED);
    const before = applyDockBadge.mock.calls.slice();
    count(peer, 4, 98);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual(before);
    count(next, 1, 1);
    await settle();
    expect(applyDockBadge.mock.calls).toEqual([...before, [serverB, 1]]);
    await advance(5_000);
    expect(peer.sent).toHaveLength(5);
    expect(next.sent).toHaveLength(3);
  });

  it("ignores a delayed context result for a superseded endpoint", async () => {
    const { bridge, resolveContext, applyDockBadge } = macBridge();
    const older = deferred<NativeContext>();
    resolveContext.mockReturnValueOnce(older.promise);
    dispose = startDockBadgeObserver(bridge);
    await settle();
    expect(resolveContext).toHaveBeenCalledTimes(1);
    await bridge.settings.connect(serverB, "mainStartup");
    await advance(5_000);
    const next = await openPeer(0, serverB);
    count(next, 1, 4);
    await settle();
    older.resolve({ serverEndpoint: serverA, platform: "macos", homePath: "/tmp" });
    await settle();
    expect(sockets).toHaveLength(1);
    expect(applyDockBadge.mock.calls).toEqual([[serverB, 4]]);
    await advance(5_000);
    expect(next.sent).toHaveLength(3);
  });

  it("does not present pending results or initiate further checks after disposal", async () => {
    const { bridge, resolveContext, applyDockBadge } = macBridge();
    dispose = startDockBadgeObserver(bridge);
    const peer = await openPeer(0, serverA);
    count(peer, 1, 2);
    await settle();
    await advance(5_000);
    expect(peer.sent).toHaveLength(3);
    dispose();
    dispose = undefined;
    count(peer, 2, 9);
    await advance(20_000);
    expect(applyDockBadge.mock.calls).toEqual([[serverA, 2]]);
    expect(resolveContext).toHaveBeenCalledTimes(2);
    expect(sockets).toHaveLength(1);
    expect(peer.readyState).toBe(MockWebSocket.CLOSED);
  });

  it.each(["browser", "linux", "windows"] as const)("does not poll in %s", async (platform) => {
    const native = platform === "browser" ? createBrowserNativeBridge() : createTauriNativeBridge(platform);
    // A working context makes an unintended poll observable even when the
    // Tauri host is unavailable in the test process.
    const resolveContext = vi.fn(async (): Promise<NativeContext> => ({
      serverEndpoint: serverA,
      platform,
      homePath: "/tmp",
    }));
    const bridge = { ...native, app: { ...native.app, resolveContext } };
    const os = Object.getOwnPropertyDescriptor(navigator, "userAgent");
    Object.defineProperty(navigator, "userAgent", {
      configurable: true,
      value: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)",
    });
    try {
      expect(bridge.app.applyDockBadge).toBeNull();
      dispose = startDockBadgeObserver(bridge);
      await settle();
      expect(resolveContext).not.toHaveBeenCalled();
      expect(sockets).toHaveLength(0);
      for (let tick = 0; tick < 3; tick++) {
        await advance(5_000);
        expect(resolveContext).not.toHaveBeenCalled();
        expect(sockets).toHaveLength(0);
      }
    } finally {
      if (os === undefined) Reflect.deleteProperty(navigator, "userAgent");
      else Object.defineProperty(navigator, "userAgent", os);
    }
  });
});
