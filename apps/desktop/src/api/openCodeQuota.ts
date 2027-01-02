import { OpenCodeGoQuotaWindow } from "@app/server-api-contract/gen/kent/api/auth/auth_pb";
import { enumValue } from "./chatWire";

export function openCodeGoQuotaPeriod(window: OpenCodeGoQuotaWindow) {
  return enumValue(window, {
    [OpenCodeGoQuotaWindow.FIVE_HOURS]: "fiveHours",
    [OpenCodeGoQuotaWindow.WEEK]: "week",
    [OpenCodeGoQuotaWindow.MONTH]: "month",
  } as const);
}
