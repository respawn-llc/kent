import { useState, type KeyboardEvent } from "react";
import * as Atom from "effect/reactivity/Atom";
import { detailedTranscript, type TranscriptSelection } from "@/app-facade";

function isFocusShortcut(event: KeyboardEvent): boolean {
  return (
    event.key === "F6" &&
    !event.altKey &&
    !event.ctrlKey &&
    !event.metaKey &&
    !event.shiftKey &&
    !event.nativeEvent.isComposing &&
    !event.defaultPrevented
  );
}

export function useChatHistoryControls() {
  const [controls] = useState(() => {
    let button: HTMLButtonElement | null = null;
    let picker: HTMLElement | null = null;
    let previous: HTMLElement | null = null;
    return {
      selection: Atom.make<TranscriptSelection>(detailedTranscript),
      setButton: (element: HTMLButtonElement | null) => {
        button = element;
      },
      setPicker(element: HTMLElement | null) {
        picker = element;
        if (element === null) previous = null;
      },
      moveFocus: (event: KeyboardEvent, from: "picker" | "chrome") => {
        if (!isFocusShortcut(event) || picker === null || button === null) return;
        const element = event.target;
        const saved = previous?.isConnected && !previous.matches(":disabled") ? previous : picker;
        if (from === "picker" && element instanceof HTMLElement) previous = element;
        event.preventDefault();
        event.stopPropagation();
        (from === "picker" ? button : saved).focus();
      },
    };
  });
  return controls;
}

export type ChatHistoryControlsModel = ReturnType<typeof useChatHistoryControls>;
