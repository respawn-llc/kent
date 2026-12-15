import { describe, expect, it } from "bun:test";

import {
  advancesAttentionNotificationRevision,
  attentionDelivery,
  attentionNotificationIDKey,
  attentionToastID,
  taskDetailInitialFocus,
} from "./attentionNotificationSurfaces";

describe("attention notification surfaces", () => {
  it("applies only the first or a newer revision for one notification ID", () => {
    expect(advancesAttentionNotificationRevision(undefined, 1)).toBe(true);
    expect(advancesAttentionNotificationRevision(1, 1)).toBe(false);
    expect(advancesAttentionNotificationRevision(2, 1)).toBe(false);
    expect(advancesAttentionNotificationRevision(1, 2)).toBe(true);
  });

  it("keeps Automatic focus-dependent while Native and In-app stay fixed", () => {
    expect(attentionDelivery("automatic", true, true)).toBe("inApp");
    expect(attentionDelivery("automatic", false, true)).toBe("native");
    expect(attentionDelivery("automatic", false, false)).toBe("inApp");
    expect(attentionDelivery("native", true, true)).toBe("native");
    expect(attentionDelivery("native", false, true)).toBe("native");
    expect(attentionDelivery("native", false, false)).toBe("inApp");
    expect(attentionDelivery("inApp", true, true)).toBe("inApp");
    expect(attentionDelivery("inApp", false, true)).toBe("inApp");
    expect(attentionDelivery("inApp", false, false)).toBe("inApp");
  });

  it("keeps notification identity distinct for each kind and UUID", () => {
    const question = attentionNotificationIDKey({ kind: "question", uuid: "shared" });
    const approval = attentionNotificationIDKey({ kind: "approval", uuid: "shared" });
    const otherQuestion = attentionNotificationIDKey({ kind: "question", uuid: "other" });

    expect(question).not.toBe(approval);
    expect(question).not.toBe(otherQuestion);
    expect(attentionNotificationIDKey({ kind: "question", uuid: "shared" })).toBe(question);
    expect(attentionToastID(question)).not.toBe(question);
  });

  it("carries the whole addressed Task focus into Task Detail", () => {
    expect(taskDetailInitialFocus({ kind: "question", askIDs: ["ask-2", "ask-1"] })).toEqual({
      kind: "question",
      askIDs: ["ask-2", "ask-1"],
    });
    expect(taskDetailInitialFocus({ kind: "approval", approvalID: "approval-b" })).toEqual({
      kind: "approval",
      approvalID: "approval-b",
    });
    expect(taskDetailInitialFocus({ kind: "interrupted_current_node" })).toEqual({
      kind: "interrupted_current_node",
    });
  });
});
