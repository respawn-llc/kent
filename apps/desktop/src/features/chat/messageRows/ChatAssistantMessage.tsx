import {
  animate,
  motion,
  useMotionTemplate,
  useMotionValue,
  type AnimationPlaybackControls,
} from "motion/react";
import { memo, useLayoutEffect, useRef, useState, type RefObject } from "react";
import type { TranscriptRenderItem } from "@/app-facade";
import type { SessionLinkSubmission } from "@/ui/markdown";
import { AnimatedSize, islandSurfaceClassName, useReducedMotion } from "@/ui";
import { StaticMarkdown, StreamingMarkdown } from "@/ui/markdown";

import { MessageFooter } from "./MessageFooter";
import "./messageRows.css";

export const ChatAssistantMessage = memo(function ChatAssistantMessage({
  item,
  previous,
  next,
  enter = false,
  onSessionLink,
}: Readonly<{
  item: Extract<TranscriptRenderItem, { kind: "assistant" }>;
  previous?: boolean | undefined;
  next?: boolean | undefined;
  enter?: boolean;
  onSessionLink?: ((submission: SessionLinkSubmission) => void) | undefined;
}>) {
  const row = useRef<HTMLDivElement>(null);
  const content = useRef<HTMLDivElement>(null);
  const reducedMotion = useReducedMotion();
  const [entering, setEntering] = useState(enter && !reducedMotion);
  const animateWidth = item.state === "live" && !reducedMotion;
  const contentWidth = useAssistantWidth(row, content, animateWidth);
  const width = useMotionTemplate`calc(${contentWidth}px + 2 * var(--assistant-outline-width))`;
  if (entering && reducedMotion) setEntering(false);
  return (
    <div
      ref={row}
      className="chat-message-row chat-message-assistant"
      data-previous={previous}
      data-next={next}
    >
      <motion.div
        className="chat-message-width chat-assistant-bubble app-region-no-drag"
        style={{ width: animateWidth ? width : undefined }}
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
                <StreamingMarkdown onSessionLink={onSessionLink} value={item.value.Text} />
              ) : (
                <StaticMarkdown onSessionLink={onSessionLink} value={item.value.Text} />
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
});

function useAssistantWidth(
  row: RefObject<HTMLDivElement | null>,
  content: RefObject<HTMLDivElement | null>,
  enabled: boolean,
) {
  const width = useMotionValue(0);
  useLayoutEffect(() => {
    const available = row.current;
    const intrinsic = content.current;
    if (!enabled || available === null || intrinsic === null) return;
    // Measure the unclipped text layout without the entrance transform.
    let target = intrinsic.offsetWidth;
    let availableWidth = available.offsetWidth;
    let animation: AnimationPlaybackControls | null = null;
    width.set(target);
    const observer = new ResizeObserver(() => {
      const measured = intrinsic.offsetWidth;
      const nextAvailable = available.offsetWidth;
      const reflow = nextAvailable !== availableWidth;
      const next = reflow ? measured : Math.max(target, measured);
      availableWidth = nextAvailable;
      if (next === target) return;
      target = next;
      animation?.stop();
      if (reflow) width.set(next);
      else animation = animate(width, next, { duration: 0.18, ease: "easeOut" });
    });
    observer.observe(intrinsic);
    observer.observe(available);
    return () => {
      observer.disconnect();
      animation?.stop();
    };
  }, [content, enabled, row, width]);
  return width;
}
