import {
  animate,
  motion,
  useMotionTemplate,
  useMotionValue,
  type AnimationPlaybackControls,
} from "motion/react";
import { useLayoutEffect, useRef, useState, type RefObject } from "react";
import type { TranscriptRenderItem } from "@/app-facade";
import { AnimatedSize, islandSurfaceClassName, useReducedMotion } from "@/ui";
import { StaticMarkdown, StreamingMarkdown } from "@/ui/markdown";

import { MessageFooter } from "./MessageFooter";
import type { MessageNeighbors } from "./messageNeighbors";
import "./messageRows.css";

export function ChatAssistantMessage({
  item,
  neighbors,
  enter = false,
}: Readonly<{
  item: Extract<TranscriptRenderItem, { kind: "assistant" }>;
  neighbors?: MessageNeighbors | undefined;
  enter?: boolean;
}>) {
  const row = useRef<HTMLDivElement>(null);
  const content = useRef<HTMLDivElement>(null);
  const reducedMotion = useReducedMotion();
  const [entering, setEntering] = useState(enter && !reducedMotion);
  const contentWidth = useAssistantWidth(row, content, item.state === "live", reducedMotion);
  const width = useMotionTemplate`calc(${contentWidth}px + 2 * var(--assistant-outline-width))`;
  if (entering && reducedMotion) setEntering(false);
  return (
    <div
      ref={row}
      className="chat-message-row chat-message-assistant"
      data-previous={neighbors?.previous}
      data-next={neighbors?.next}
    >
      <motion.div
        className="chat-message-width chat-assistant-bubble app-region-no-drag"
        style={{ width: reducedMotion ? undefined : width }}
        data-entering={entering || undefined}
        onAnimationEnd={(event) => {
          if (event.target === event.currentTarget) setEntering(false);
        }}
      >
        <div className={`chat-message-island ${islandSurfaceClassName(1)}`} aria-hidden="true" />
        <section className="chat-assistant-foreground">
          <AnimatedSize className="justify-start" growthOnly={item.state === "live"} reflowRef={row}>
            <div className="chat-message-content" ref={content}>
              {item.state === "live" ? (
                <StreamingMarkdown value={item.value.Text} />
              ) : (
                <StaticMarkdown value={item.value.Text} />
              )}
              {item.state === "committed" && (
                <MessageFooter text={item.value.Text} committedAt={item.value.committed_at_unix_ms} />
              )}
            </div>
          </AnimatedSize>
        </section>
      </motion.div>
    </div>
  );
}

function useAssistantWidth(
  row: RefObject<HTMLDivElement | null>,
  content: RefObject<HTMLDivElement | null>,
  live: boolean,
  reducedMotion: boolean,
) {
  const width = useMotionValue(0);
  useLayoutEffect(() => {
    const available = row.current;
    const intrinsic = content.current;
    if (reducedMotion || available === null || intrinsic === null) return;
    // Measure the unclipped text layout without the entrance transform.
    let target = intrinsic.offsetWidth;
    let availableWidth = available.offsetWidth;
    let animation: AnimationPlaybackControls | null = null;
    width.set(target);
    const observer = new ResizeObserver(() => {
      const measured = intrinsic.offsetWidth;
      const nextAvailable = available.offsetWidth;
      const reflow = nextAvailable !== availableWidth;
      const next = live && !reflow ? Math.max(target, measured) : measured;
      availableWidth = nextAvailable;
      if (next === target) return;
      target = next;
      animation?.stop();
      if (reflow || !live) width.set(next);
      else animation = animate(width, next, { duration: 0.18, ease: "easeOut" });
    });
    observer.observe(intrinsic);
    observer.observe(available);
    return () => {
      observer.disconnect();
      animation?.stop();
    };
  }, [content, live, reducedMotion, row, width]);
  return width;
}
