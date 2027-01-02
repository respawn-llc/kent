// Adapted from Vercel AI Elements Shimmer (Apache-2.0).
// https://github.com/vercel/ai-elements
import type { ReactNode } from "react";

import { cx } from "./classes";
import { useOpacityExit, useReducedMotion } from "./motion";
import "./Shimmer.css";

export function Shimmer({
  loading,
  text,
  children,
  className,
}: Readonly<{ loading: boolean; text?: string; children: ReactNode; className?: string }>) {
  const reducedMotion = useReducedMotion();
  const phase = useOpacityExit(loading);
  const Container = text === undefined ? "div" : "span";
  return (
    <Container className={cx("relative", className)} data-shimmer={reducedMotion ? "static" : "animated"}>
      {(loading || (phase === "exiting" && !reducedMotion)) && (
        <span
          className={cx(
            "shimmer-placeholder pointer-events-none",
            text === undefined ? "rounded-[inherit]" : "inline-block bg-clip-text text-transparent",
            (text === undefined || !loading) && "absolute inset-0",
            !loading && "opacity-0",
          )}
        >
          {text}
        </span>
      )}
      <Container className={cx("shimmer-content", loading && "absolute inset-0 opacity-0")} inert={loading}>
        {children}
      </Container>
    </Container>
  );
}
