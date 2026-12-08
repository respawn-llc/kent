import attentionEnglish from "./attentionEn.json";

const interruptionCopy = new Map<string, string>(Object.entries(attentionEnglish.interruptionReasonCopy));

export function attentionInterruptionCopyKey(reason: string | undefined): string {
  const key = reason === undefined ? undefined : interruptionCopy.get(reason);
  return key === undefined
    ? "app.attention.interruptedCurrentNodeFallback"
    : `app.attention.interruptionCopy.${key}`;
}
