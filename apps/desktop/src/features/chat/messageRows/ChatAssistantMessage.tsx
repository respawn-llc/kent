import { memo, useLayoutEffect, useRef, useState, type RefObject } from "react";
import { timestampMillis } from "@/api";
import type { TranscriptRenderItem } from "@/app-facade";
import { AnimatedSize, islandSurfaceClassName, useReducedMotion } from "@/ui";
import { StaticMarkdown, StreamingMarkdown } from "@/ui/markdown";

import { MessageFooter } from "./MessageFooter";
import "./messageRows.css";

export const ChatAssistantMessage = memo(function ChatAssistantMessage({
  item,
  previous,
  next,
  enter = false,
}: Readonly<{
  item: Extract<TranscriptRenderItem, { kind: "assistant" }>;
  previous?: boolean | undefined;
  next?: boolean | undefined;
  enter?: boolean;
}>) {
  const row = useRef<HTMLDivElement>(null);
  const bubble = useRef<HTMLDivElement>(null);
  const content = useRef<HTMLDivElement>(null);
  const reducedMotion = useReducedMotion();
  const [entering, setEntering] = useState(enter && !reducedMotion);
  useAssistantWidthMotion(row, bubble, content, item.state === "live" && !reducedMotion);
  if (entering && reducedMotion) setEntering(false);
  return (
    <div
      ref={row}
      className="chat-message-row chat-message-assistant"
      data-previous={previous}
      data-next={next}
    >
      {/* WebKit needs separate elements to run the width and entrance animations together. */}
      <div ref={bubble} className="chat-message-width">
        <div
          className="chat-assistant-bubble app-region-no-drag"
          data-entering={entering || undefined}
          onAnimationEnd={(event) => {
            if (event.target === event.currentTarget) setEntering(false);
          }}
        >
          <div className={`chat-message-island ${islandSurfaceClassName(1)}`} aria-hidden="true" />
          <section className="chat-assistant-foreground">
            <AnimatedSize
              className="justify-start"
              contentClassName="w-max"
              growthOnly={item.state === "live"}
              reflowRef={row}
            >
              <div className="chat-message-content" ref={content}>
                {item.state === "live" ? (
                  <StreamingMarkdown value={item.value.Text} />
                ) : (
                  <StaticMarkdown value={item.value.text} />
                )}
                {item.state === "committed" && (
                  <MessageFooter
                    text={item.value.text}
                    committedAt={
                      item.value.committedAt === undefined ? null : timestampMillis(item.value.committedAt)
                    }
                  />
                )}
              </div>
            </AnimatedSize>
          </section>
        </div>
      </div>
    </div>
  );
});

function useAssistantWidthMotion(
  row: RefObject<HTMLDivElement | null>,
  bubble: RefObject<HTMLDivElement | null>,
  content: RefObject<HTMLDivElement | null>,
  enabled: boolean,
) {
  useLayoutEffect(() => {
    const available = row.current;
    const surface = bubble.current;
    const intrinsic = content.current;
    if (!enabled || available === null || surface === null || intrinsic === null) return;
    let contentWidth = intrinsic.offsetWidth;
    let availableWidth = available.offsetWidth;
    let naturalWidth = surface.offsetWidth;
    let animation: Animation | undefined;
    const observer = new ResizeObserver(() => {
      const nextContent = intrinsic.offsetWidth;
      const nextAvailable = available.offsetWidth;
      const reflow = nextAvailable !== availableWidth;
      if (!reflow && nextContent === contentWidth) return;
      availableWidth = nextAvailable;
      contentWidth = nextContent;
      const from = animation?.playState === "running" ? surface.offsetWidth : naturalWidth;
      animation?.finish();
      animation = undefined;
      naturalWidth = surface.offsetWidth;
      if (!reflow && from > 0 && naturalWidth > from) {
        // The animation expires back to fit-content even if JS stops rendering frames.
        animation = surface.animate(
          { width: [`${String(from)}px`, `${String(naturalWidth)}px`] },
          {
            duration: 180,
            easing: "ease-out",
            fill: "backwards",
          },
        );
      }
    });
    observer.observe(intrinsic);
    observer.observe(available);
    return () => {
      observer.disconnect();
      animation?.finish();
    };
  }, [bubble, content, enabled, row]);
}
