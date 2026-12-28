import * as Atom from "effect/reactivity/Atom";
import type { ChatSessionTarget } from "@/api";

export const chatQuestionBatchSelection = Atom.make<
  Readonly<{ target: ChatSessionTarget; uuid: string; locationKey: string }> | null
>(null);
