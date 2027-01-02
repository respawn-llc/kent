import type { TFunction } from "i18next";
import { SpeechFailure, SpeechOperationError, SpeechTransportError } from "@/api";
import { SpeechActionError } from "./capture";

export function speechFailureMessage(error: unknown, t: TFunction): string {
  if (error instanceof SpeechActionError) return speechFailureMessage(error.cause, t);
  if (error instanceof DOMException) {
    if (error.name === "NotAllowedError") return t("speech.errors.permission");
    if (error.name === "NotFoundError" || error.name === "NotReadableError") return t("speech.errors.device");
  }
  if (error instanceof SpeechOperationError) return t(`speech.errors.${error.reason}`);
  if (error instanceof SpeechTransportError) return t("speech.errors.transfer");
  if (error instanceof SpeechFailure) {
    const guidance = speechUploadGuidance(error, t);
    return error.connectionID === null
      ? guidance
      : `${t("speech.connection", { connection: error.connectionID })}\n${guidance}`;
  }
  return t("speech.errors.recording");
}

function speechUploadGuidance(error: SpeechFailure, t: TFunction): string {
  switch (error.kind) {
    case "unavailable":
      return t("speech.errors.unavailable");
    case "input":
      return t("speech.errors.uploadFormat");
    case "size-limit":
      return t("speech.errors.size");
    case "connection":
      return t("speech.errors.connection");
    case "provider":
      return error.httpStatus === null
        ? t("speech.errors.transcription")
        : t("speech.providerRejected", { status: error.httpStatus });
  }
}
