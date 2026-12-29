import type { TaskStatus } from "@/api";
import type { BadgeTone } from "@/ui";

export function taskStatusTone(status: TaskStatus): BadgeTone {
  if (status.kind === "done") {
    return "success";
  }
  if (status.kind === "running" || status.kind === "queued") {
    return "info";
  }
  if (status.kind === "interrupted") {
    return "danger";
  }
  if (
    status.kind === "waiting_approval" ||
    status.kind === "waiting_question" ||
    status.attentionTypes.length > 0
  ) {
    return "warning";
  }
  return "neutral";
}
