import { useCallback } from "react";
import { useTranslation } from "react-i18next";

import { reportNonCancelledError, requestFailureMessage, useStatusController } from "@/app-facade";

export function useBoardLoadErrorReporter(): (error: unknown) => void {
  const { t } = useTranslation();
  const { push } = useStatusController();
  return useCallback(
    (error: unknown) => {
      reportNonCancelledError(error, (failure) => {
        push({
          body: requestFailureMessage(failure, t, t("app.requestFailure.generic")),
          durationMs: Infinity,
          id: "board-load-error",
          title: t("board.loadFailed"),
          tone: "danger",
        });
      });
    },
    [push, t],
  );
}
