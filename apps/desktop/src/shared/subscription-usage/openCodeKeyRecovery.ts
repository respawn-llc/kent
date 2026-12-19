import type { TFunction } from "i18next";

export function openCodeMissingKey(
  t: TFunction,
  environment: Readonly<{ environmentVariable: string | null; envFile: string | null }>,
) {
  const { environmentVariable: variable, envFile: file } = environment;
  if (variable === null) return t("subscriptionUsage.openCode.missingKeyWithoutReference");
  return file === null
    ? t("subscriptionUsage.openCode.missingKey", { variable })
    : t("subscriptionUsage.openCode.missingKeyWithFile", { variable, file });
}
