import * as Atom from "effect/reactivity/Atom";
import { createContext } from "react";
import type { ParsedLocation } from "@tanstack/react-router";
import type { ChatSessionTarget } from "@/api";

export const ChatQuestionBatchRoute = createContext<Readonly<{
  location: ParsedLocation;
  reveal?(): void;
}> | null>(null);

export const chatQuestionBatchSelection = Atom.make<Readonly<{
  target: ChatSessionTarget;
  uuid: string;
  location: ParsedLocation;
}> | null>(null);
