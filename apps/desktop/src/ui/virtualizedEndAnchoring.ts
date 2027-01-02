import { useCallback, useRef } from "react";
import {
  observeElementOffset,
  observeElementRect,
  type Virtualizer,
  type VirtualizerOptions,
} from "@tanstack/react-virtual";

import { prefersReducedMotion } from "./motion";
import { useStableCallback } from "./useStableCallback";

export type VirtualizedEndAnchoring = Readonly<{
  followEnabled: boolean;
  threshold: number;
  onEndChange(atEnd: boolean): void;
  onTailFollowingChange?(following: boolean): void;
  scrollRequest: Readonly<{ kind: "open" | "follow" | "jump" }> | null;
}>;

type ListVirtualizer = Virtualizer<HTMLDivElement, Element>;
type ListOptions = VirtualizerOptions<HTMLDivElement, Element>;

export function useVirtualizedEndAnchoring(
  mode: VirtualizedEndAnchoring | undefined,
  emptyProjection: boolean,
) {
  const end = useRef<boolean | null>(null);
  const pendingInstantScroll = useRef(false);
  const publish = useStableCallback((instance: ListVirtualizer) => {
    if (mode === undefined) return;
    const atEnd = instance.isAtEnd();
    const wasAtEnd = end.current;
    // A projection with no readable rows fits at any scroll position.
    // Keep a historical position through that incidental change in geometry.
    if (atEnd && wasAtEnd === false && emptyProjection && !pendingInstantScroll.current) return;
    end.current = atEnd;
    if (wasAtEnd !== atEnd) mode.onTailFollowingChange?.(atEnd);
    if (end.current) pendingInstantScroll.current = false;
    mode.onEndChange(instance.isAtEnd(mode.threshold));
  });
  const canFollow = useStableCallback(() => mode?.followEnabled === true && end.current === true);
  const observeOffset = useCallback<ListOptions["observeElementOffset"]>(
    (instance, callback) =>
      observeElementOffset(instance, (offset, scrolling) => {
        callback(offset, scrolling);
        publish(instance);
      }),
    [publish],
  );
  const observeRect = useCallback<ListOptions["observeElementRect"]>(
    (instance, callback) =>
      observeElementRect(instance, (rect) => {
        const following = canFollow() && !instance.hasUnobservedScrollAwayFromEnd();
        callback(rect);
        // Resize already moves the viewport. Keep its tail aligned in the same
        // frame rather than restarting a second, lagging scroll animation.
        if (following) instance.scrollToEnd({ behavior: "auto" });
        publish(instance);
      }),
    [canFollow, publish],
  );
  const applyScrollRequest = useStableCallback((instance: ListVirtualizer) => {
    const request = mode?.scrollRequest;
    if (request == null) return;
    // The browser can move before delivering its scroll event. A late
    // composer/layout update must not send that reader back to the end.
    if (request.kind === "follow" && instance.hasUnobservedScrollAwayFromEnd()) return;
    const smooth = request.kind === "jump" && !emptyProjection && !prefersReducedMotion();
    // An instant bottom request remains a bottom target while opening hydration
    // changes membership, rather than an index in the previous short window.
    pendingInstantScroll.current = !smooth;
    instance.scrollToEnd({ behavior: smooth ? "smooth" : "auto" });
  });
  const cancelScrollRequest = useCallback((instance: ListVirtualizer) => {
    pendingInstantScroll.current = false;
    instance.cancelScroll();
  }, []);
  const onChange = useStableCallback((instance: ListVirtualizer) => {
    if (mode === undefined) return;
    if (pendingInstantScroll.current) instance.scrollToEnd({ behavior: "auto" });
    publish(instance);
  });
  return {
    applyScrollRequest,
    cancelScrollRequest,
    publishFittingEnd: (instance: ListVirtualizer) => {
      const element = instance.scrollElement;
      if (element !== null && element.scrollHeight <= element.clientHeight) publish(instance);
    },
    options:
      mode === undefined
        ? {}
        : {
            anchorTo: "end" as const,
            // Near the end is enough to hide the jump control, not to move the viewport.
            scrollEndThreshold: 1,
            observeElementOffset: observeOffset,
            observeElementRect: observeRect,
            onChange,
          },
  };
}
