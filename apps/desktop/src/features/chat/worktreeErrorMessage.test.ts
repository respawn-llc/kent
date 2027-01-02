import { beforeAll, expect, it } from "bun:test";
import { partialWorktreeDeletionError } from "@/test-support/api";
import { appI18n, initializeI18n } from "@/i18n";
import { worktreeErrorMessage } from "./worktreeErrorMessage";

beforeAll(initializeI18n);

it.each([undefined, {}])(
  "reports the retained moves without exposing unstructured diagnostics: %j",
  (blocked) => {
    const diagnostic = "A background process still owns this Worktree";
    const sessionCount = 50n;
    const error = partialWorktreeDeletionError({
      retargetedSessions: sessionCount,
      diagnostic,
      blocked,
    });
    const message = worktreeErrorMessage(error, appI18n.t);
    expect(message).not.toContain(diagnostic);
    expect(message).toContain(
      appI18n.t("chat.worktree.deletePartial", { sessionCount: sessionCount.toString() }),
    );
  },
);
