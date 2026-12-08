import { act, waitFor } from "@testing-library/react";
import { expect, it } from "bun:test";
import { ContractError, type ChatTranscriptPage } from "@/api";
import { QueryClient } from "@tanstack/react-query";
import { hydration, page, row } from "@/test-support/transcript-window";
import { deferred, runtimeApi, runtimeHost, RuntimeHarness, target } from "@/test-support/chat-runtime";

async function history(observeRows = false) {
  const response = deferred<ChatTranscriptPage>();
  const fixture = runtimeApi({
    pages: [
      Promise.resolve(page([row(30)], 300)),
      Promise.resolve(page([row(20)], 200, 300)),
      Promise.resolve(page([row(10)], 100, 200)),
      response.promise,
    ],
  });
  const owner = new RuntimeHarness(fixture.api, target, new QueryClient(), runtimeHost());
  owner.start();
  await waitForSnapshot(owner, () => owner.snapshot.transcript.opening.kind === "ready");
  if (observeRows) {
    await act(async () =>
      fixture.handlers[0]?.onEvent({
        sequence: 1,
        kind: "hydration",
        payload: hydration([row(30)]),
      }),
    );
  }
  for (const cursor of [200, 100]) {
    owner.transcript.dispatch({ kind: "edge-visit", direction: "older", older: true, newer: false });
    await waitForSnapshot(
      owner,
      () =>
        owner.snapshot.transcript.older.kind === "idle" && owner.snapshot.transcript.older.cursor === cursor,
    );
  }
  owner.transcript.dispatch({
    kind: "history-viewport",
    edges: { older: false, newer: false },
    rows: [row(10), row(20)],
  });
  await waitForSnapshot(owner, () => owner.snapshot.transcript.newer.cursor === 300);
  const reloadLatest = () => {
    owner.transcript.dispatch({ kind: "latest-reload-start" });
  };
  return { owner, fixture, response, reloadLatest };
}

it("fulfills a pending Jump from replacement hydration and ignores its delayed newest response", async () => {
  const view = await history();
  view.reloadLatest();
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(true);
  await act(async () =>
    view.fixture.handlers[0]?.onEvent({ sequence: 1, kind: "hydration", payload: hydration([row(50)], 1) }),
  );
  await waitFor(() => {
    expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  });
  await act(async () => {
    view.response.resolve(page([row(40)], 400));
  });
  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([50]);
  view.owner.dispose();
});

it("retains tail installation when a committed row arrives before the next host render", async () => {
  const view = await history();
  view.reloadLatest();
  const previousTailInstallation = view.owner.snapshot.transcriptPresentationUpdate.tailInstallation;
  const overloadNotice = {
    ...row(60),
    Kind: "notice",
    User: null,
    Notice: { Reason: "provider_overload", Severity: "info" },
  } as const;

  await act(async () => {
    view.fixture.handlers[0]?.onEvent({
      sequence: 1,
      kind: "hydration",
      payload: hydration([row(50)], 1),
    });
    view.fixture.handlers[0]?.onEvent({
      sequence: 2,
      kind: "committed_row",
      payload: overloadNotice,
    });
  });

  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  expect(view.owner.snapshot.transcript.newer.cursor).toBeNull();
  expect(view.owner.snapshot.transcriptPresentationUpdate.kind).toBe("content");
  expect(view.owner.snapshot.transcriptPresentationUpdate.tailInstallation).toBeDefined();
  expect(view.owner.snapshot.transcriptPresentationUpdate.tailInstallation).not.toBe(
    previousTailInstallation,
  );
  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([50, 60]);
  view.owner.dispose();
});

it("keeps live rows committed during Jump to latest when its page read is stale", async () => {
  const response = deferred<ChatTranscriptPage>();
  const fixture = runtimeApi({
    pages: [
      Promise.resolve(page([row(30)], 300)),
      Promise.resolve(page([row(20)], 200, 300)),
      Promise.resolve(page([row(10)], 100, 200)),
      response.promise,
    ],
  });
  const owner = new RuntimeHarness(fixture.api, target, new QueryClient(), runtimeHost());
  owner.start();
  await waitForSnapshot(owner, () => owner.snapshot.transcript.opening.kind === "ready");
  await act(async () =>
    fixture.handlers[0]?.onEvent({ sequence: 1, kind: "hydration", payload: hydration([row(30)]) }),
  );
  for (const cursor of [200, 100]) {
    owner.transcript.dispatch({ kind: "edge-visit", direction: "older", older: true, newer: false });
    await waitForSnapshot(
      owner,
      () =>
        owner.snapshot.transcript.older.kind === "idle" && owner.snapshot.transcript.older.cursor === cursor,
    );
  }
  owner.transcript.dispatch({
    kind: "history-viewport",
    edges: { older: false, newer: false },
    rows: [row(10), row(20)],
  });
  await waitForSnapshot(owner, () => owner.snapshot.transcript.newer.cursor === 300);
  owner.transcript.dispatch({ kind: "latest-reload-start" });
  await waitFor(() => {
    expect(fixture.getTranscriptPage).toHaveBeenCalledTimes(4);
  });
  const overloadNotice = {
    ...row(50),
    Kind: "notice",
    User: null,
    Notice: { Reason: "provider_overload", Severity: "info" },
  } as const;
  await act(async () =>
    fixture.handlers[0]?.onEvent({ sequence: 2, kind: "committed_row", payload: overloadNotice }),
  );
  await act(async () => {
    response.resolve(page([row(40)], 400));
  });
  await waitFor(() => {
    expect(owner.snapshot.transcript.latestReloadPending).toBe(false);
  });
  expect(owner.snapshot.transcriptPresentationUpdate.tailInstallation).toBeDefined();
  expect(
    owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([40, 50]);
  owner.dispose();
});

it("keeps a live row after a newer-page read reaches the tail before stale reload success", async () => {
  const view = await history(true);
  const newer = deferred<ChatTranscriptPage>();
  const latest = deferred<ChatTranscriptPage>();
  view.fixture.getTranscriptPage
    .mockImplementationOnce(async () => newer.promise)
    .mockImplementationOnce(async () => latest.promise);
  view.owner.transcript.dispatch({
    kind: "edge-visit",
    direction: "newer",
    older: false,
    newer: true,
  });
  await waitFor(() => {
    expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(4);
  });
  view.owner.transcript.dispatch({ kind: "latest-reload-start" });
  await waitFor(() => {
    expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(5);
  });

  await act(async () => {
    newer.resolve(page([row(40)], 300));
  });
  await waitFor(() => {
    expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  });
  const adjacentReadReachedTail =
    view.owner.snapshot.transcriptPresentationUpdate.tailInstallation !== undefined;
  const overloadNotice = {
    ...row(50),
    Kind: "notice",
    User: null,
    Notice: { Reason: "provider_overload", Severity: "info" },
  } as const;
  await act(async () =>
    view.fixture.handlers[0]?.onEvent({ sequence: 2, kind: "committed_row", payload: overloadNotice }),
  );
  const latestReloadSettledBeforeStaleResponse = !view.owner.snapshot.transcript.latestReloadPending;

  await act(async () => {
    latest.resolve(page([row(40)], 300));
  });
  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([10, 20, 40, 50]);
  expect(latestReloadSettledBeforeStaleResponse).toBe(true);
  expect(adjacentReadReachedTail).toBe(true);
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  view.owner.dispose();
});

it("keeps a committed notice for an active newer read when Jump returns a malformed page", async () => {
  const view = await history(true);
  const newer = deferred<ChatTranscriptPage>();
  const latest = deferred<ChatTranscriptPage>();
  view.fixture.getTranscriptPage
    .mockImplementationOnce(async () => newer.promise)
    .mockImplementationOnce(async () => latest.promise);
  view.owner.transcript.dispatch({
    kind: "edge-visit",
    direction: "newer",
    older: false,
    newer: true,
  });
  await waitFor(() => {
    expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(4);
  });
  view.reloadLatest();
  await waitFor(() => {
    expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(5);
  });
  const overloadNotice = {
    ...row(50),
    Kind: "notice",
    User: null,
    Notice: { Reason: "provider_overload", Severity: "info" },
  } as const;
  await act(async () =>
    view.fixture.handlers[0]?.onEvent({ sequence: 2, kind: "committed_row", payload: overloadNotice }),
  );
  await act(async () => {
    latest.resolve(page([row(40), row(40)], 400));
  });
  await waitFor(() => {
    expect(view.owner.snapshot.observation.kind).toBe("error");
  });
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  expect(view.owner.snapshot.transcript.latestReloadFailure).toBeNull();

  await act(async () => {
    newer.resolve(page([row(40)], 300));
  });
  await waitFor(() => {
    expect(view.owner.snapshot.transcript.newer.cursor).toBeNull();
  });
  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([10, 20, 40, 50]);
  view.owner.dispose();
});

it("keeps a committed row when the latest-page reload returns an empty tail", async () => {
  const view = await history(true);
  view.reloadLatest();
  await waitFor(() => {
    expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(4);
  });
  await act(async () =>
    view.fixture.handlers[0]?.onEvent({ sequence: 2, kind: "committed_row", payload: row(50) }),
  );

  await act(async () => {
    view.response.resolve(page([], 400));
  });

  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([50]);
  expect(view.owner.snapshot.transcript.newer.cursor).toBeNull();
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  view.owner.dispose();
});

it("keeps a committed row when a newer-page read returns an empty tail", async () => {
  const view = await history(true);
  view.owner.transcript.dispatch({
    kind: "edge-visit",
    direction: "newer",
    older: false,
    newer: true,
  });
  await waitFor(() => {
    expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(4);
  });
  await act(async () =>
    view.fixture.handlers[0]?.onEvent({ sequence: 2, kind: "committed_row", payload: row(50) }),
  );

  await act(async () => {
    view.response.resolve(page([], 300));
  });

  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([10, 20, 50]);
  expect(view.owner.snapshot.transcript.newer.cursor).toBeNull();
  view.owner.dispose();
});

it("prevents duplicate latest reloads and keeps loaded history after failure", async () => {
  const view = await history();
  view.reloadLatest();
  view.reloadLatest();
  expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(4);
  const failure = new Error("Unavailable");
  await act(async () => {
    view.response.reject(failure);
  });
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  expect(view.owner.snapshot.transcript.latestReloadFailure).toBe(failure);
  expect(view.owner.snapshot.transcript.newer.cursor).not.toBeNull();
  view.fixture.getTranscriptPage.mockResolvedValueOnce(page([row(80)], 800));
  view.reloadLatest();
  await waitFor(() => {
    expect(view.owner.snapshot.transcript.newer.cursor).toBeNull();
  });
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  expect(view.owner.snapshot.transcript.latestReloadFailure).toBeNull();
  view.owner.dispose();
});

it("routes a current latest-page ContractError through transcript diagnostics only", async () => {
  const view = await history();
  const failure = new ContractError("Newest page failed validation.");
  view.reloadLatest();
  await waitFor(() => {
    expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(4);
  });
  await act(async () => {
    view.response.reject(failure);
  });
  await waitFor(() => {
    expect(view.owner.snapshot.observation.kind).toBe("error");
  });
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  expect(view.owner.snapshot.transcript.latestReloadFailure).toBeNull();
  expect(view.owner.snapshot.transcript.newer.cursor).not.toBeNull();
  view.owner.dispose();
});

it("starts another newest reload after hydration fulfills a prior reload", async () => {
  const view = await history();
  view.reloadLatest();
  await act(async () =>
    view.fixture.handlers[0]?.onEvent({
      kind: "hydration",
      sequence: 1,
      payload: {
        ...hydration([row(50)], 1),
        TailSegment: { Entries: [row(50)], OlderCursor: 500, HasMoreAbove: true },
      },
    }),
  );
  view.fixture.getTranscriptPage
    .mockResolvedValueOnce(page([row(40)], 400, 500))
    .mockResolvedValueOnce(page([row(30)], 300, 400))
    .mockResolvedValueOnce(page([row(80)], 800));
  for (const cursor of [400, 300]) {
    view.owner.transcript.dispatch({ kind: "edge-visit", direction: "older", older: true, newer: false });
    await waitFor(() => {
      expect(view.owner.snapshot.transcript.older).toEqual({ kind: "idle", cursor });
    });
  }
  view.owner.transcript.dispatch({
    kind: "history-viewport",
    edges: { older: false, newer: false },
    rows: [row(30), row(40)],
  });
  await waitForSnapshot(view.owner, () => view.owner.snapshot.transcript.newer.cursor === 500);
  view.reloadLatest();
  await waitFor(() => {
    expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  });
  expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(7);
  await act(async () => {
    view.response.reject(new Error("Obsolete newest read"));
  });
  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([80]);
  view.owner.dispose();
});

it("ignores a contract failure from a retired latest read while a newer reload is active", async () => {
  const view = await history();
  const latest = deferred<ChatTranscriptPage>();
  view.reloadLatest();
  await waitFor(() => {
    expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(4);
  });
  await act(async () =>
    view.fixture.handlers[0]?.onEvent({
      kind: "hydration",
      sequence: 1,
      payload: {
        ...hydration([row(50)], 1),
        TailSegment: { Entries: [row(50)], OlderCursor: 500, HasMoreAbove: true },
      },
    }),
  );
  await waitFor(() => {
    expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  });

  view.fixture.getTranscriptPage
    .mockResolvedValueOnce(page([row(40)], 400, 500))
    .mockResolvedValueOnce(page([row(30)], 300, 400))
    .mockImplementationOnce(async () => latest.promise);
  for (const cursor of [400, 300]) {
    view.owner.transcript.dispatch({ kind: "edge-visit", direction: "older", older: true, newer: false });
    await waitFor(() => {
      expect(view.owner.snapshot.transcript.older).toEqual({ kind: "idle", cursor });
    });
  }
  view.owner.transcript.dispatch({
    kind: "history-viewport",
    edges: { older: false, newer: false },
    rows: [row(30), row(40)],
  });
  await waitForSnapshot(view.owner, () => view.owner.snapshot.transcript.newer.cursor === 500);
  view.reloadLatest();
  await waitFor(() => {
    expect(view.fixture.getTranscriptPage).toHaveBeenCalledTimes(7);
  });
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(true);

  await act(async () => {
    view.response.reject(new ContractError("Obsolete page failed decoding."));
  });
  expect(view.owner.snapshot.observation.kind).not.toBe("error");
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(true);
  await act(async () => {
    latest.resolve(page([row(80)], 800));
  });
  await waitFor(() => {
    expect(view.owner.snapshot.transcript.newer.cursor).toBeNull();
  });
  expect(view.owner.snapshot.observation.kind).not.toBe("error");
  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([80]);
  view.owner.dispose();
});

it("does not wait for an adjacent read and ignores it after latest reload replaces the window", async () => {
  const view = await history();
  const adjacent = deferred<ChatTranscriptPage>();
  view.fixture.getTranscriptPage
    .mockImplementationOnce(async () => adjacent.promise)
    .mockResolvedValueOnce(page([row(80)], 800));
  view.owner.transcript.dispatch({ kind: "edge-visit", direction: "older", older: true, newer: false });
  view.reloadLatest();
  await waitFor(() => {
    expect(view.owner.snapshot.transcript.newer.cursor).toBeNull();
  });
  await act(async () => {
    adjacent.resolve(page([row(5)], null, 100));
  });
  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([80]);
  view.owner.dispose();
});

it("keeps an admitted history page when it settles before a failed latest reload", async () => {
  const view = await history();
  const adjacent = deferred<ChatTranscriptPage>();
  const latest = deferred<ChatTranscriptPage>();
  const failure = new Error("Latest page unavailable");
  view.fixture.getTranscriptPage.mockReturnValueOnce(adjacent.promise).mockReturnValueOnce(latest.promise);
  view.owner.transcript.dispatch({ kind: "edge-visit", direction: "older", older: true, newer: false });
  view.owner.transcript.dispatch({ kind: "latest-reload-start" });
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(true);

  await act(async () => {
    adjacent.resolve(page([row(5)], null, 100));
  });
  await waitFor(() => {
    expect(
      view.owner.snapshot.transcript.items.flatMap((item) =>
        "row" in item ? [item.row.Locator.event_sequence] : [],
      ),
    ).toEqual([5, 10, 20]);
  });

  await act(async () => {
    latest.reject(failure);
  });
  expect(view.owner.snapshot.transcript.latestReloadPending).toBe(false);
  expect(view.owner.snapshot.transcript.latestReloadFailure).toBe(failure);
  expect(
    view.owner.snapshot.transcript.items.flatMap((item) =>
      "row" in item ? [item.row.Locator.event_sequence] : [],
    ),
  ).toEqual([5, 10, 20]);
  view.owner.dispose();
});

it("ends local latest-reload feedback on departure", async () => {
  const view = await history();
  view.reloadLatest();
  const itemsBeforeDeparture = view.owner.snapshot.transcript.items;
  await act(async () => {
    view.owner.dispose();
  });
  await act(async () => {
    view.response.resolve(page([row(50)], 1));
  });
  expect(view.owner.snapshot.transcript.items).toBe(itemsBeforeDeparture);
});

it("keeps a failed directional boundary retryable with its opaque cursor", async () => {
  const failed = deferred<ChatTranscriptPage>();
  const fixture = runtimeApi({
    pages: [
      Promise.resolve(page([row(30)], 300)),
      failed.promise,
      Promise.resolve(page([row(20)], 200, 300)),
    ],
  });
  const owner = new RuntimeHarness(fixture.api, target, new QueryClient(), runtimeHost());
  owner.start();
  await waitForSnapshot(owner, () => owner.snapshot.transcript.opening.kind === "ready");
  owner.transcript.dispatch({ kind: "edge-visit", direction: "older", older: true, newer: false });
  failed.reject(new Error("Unavailable"));
  await waitForSnapshot(owner, () => owner.snapshot.transcript.older.kind === "error");
  owner.transcript.dispatch({ kind: "retry", direction: "older" });
  await waitForSnapshot(
    owner,
    () => owner.snapshot.transcript.older.kind === "idle" && owner.snapshot.transcript.older.cursor === 200,
  );
  expect(fixture.getTranscriptPage).toHaveBeenCalledTimes(3);
  owner.dispose();
});

async function waitForSnapshot(owner: RuntimeHarness, ready: () => boolean) {
  await waitFor(() => {
    expect(ready()).toBe(true);
  });
}
