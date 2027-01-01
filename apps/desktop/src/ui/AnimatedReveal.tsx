import { AnimatePresence, motion, useMotionValue, usePresence } from "motion/react";
import { useEffect, useLayoutEffect, type CSSProperties, type ReactElement, type ReactNode } from "react";

import { AnimatedSize } from "./AnimatedSize";
import { motionDurationFromCSSVar, useReducedMotion } from "./motion";

const revealStyles = {
  expand: { overflow: "hidden" },
  fade: {},
  "collapse-center": {
    overflow: "hidden",
    display: "flex",
    flexDirection: "column",
    justifyContent: "center",
  },
} satisfies Record<string, CSSProperties>;

function useRevealPresence(reducedMotion: boolean) {
  const [present, safeToRemove] = usePresence(reducedMotion);
  useEffect(() => {
    if (reducedMotion && !present) safeToRemove();
  }, [present, reducedMotion, safeToRemove]);
  return { present, shouldRender: present || !reducedMotion };
}

export function AnimatedSwitch({
  contentKey,
  children,
}: Readonly<{ contentKey: string | undefined; children: ReactElement }>) {
  if (contentKey === undefined) return children;
  return (
    <AnimatedSize className="justify-center overflow-visible" contentClassName="relative grid items-center">
      <AnimatePresence initial={false}>
        <SwitchPanel key={contentKey}>{children}</SwitchPanel>
      </AnimatePresence>
    </AnimatedSize>
  );
}

function SwitchPanel({ children }: Readonly<{ children: ReactNode }>) {
  const reducedMotion = useReducedMotion();
  const { present, shouldRender } = useRevealPresence(reducedMotion);
  const opacity = useMotionValue(1);
  useLayoutEffect(() => {
    if (reducedMotion) opacity.jump(1);
  }, [opacity, reducedMotion]);
  if (!shouldRender) return null;
  const duration = motionDurationFromCSSVar("--motion-fast", 140, reducedMotion) / 1000;
  return (
    <motion.div
      className={present ? "min-w-0" : "absolute inset-x-0"}
      inert={!present}
      style={{ opacity }}
      initial={reducedMotion ? false : { opacity: 0 }}
      animate={{ opacity: 1, transition: { duration, delay: duration } }}
      exit={{ opacity: 0, transition: { duration } }}
    >
      {children}
    </motion.div>
  );
}

export function AnimatedReveal({
  children,
  enter = true,
  className,
  variant = "expand",
}: Readonly<{
  children: ReactNode;
  enter?: boolean;
  className?: string;
  variant?: "expand" | "fade" | "collapse-center";
}>) {
  const reducedMotion = useReducedMotion();
  const { present, shouldRender } = useRevealPresence(reducedMotion);
  if (!shouldRender) return null;
  return (
    <motion.div
      className={className}
      inert={!present}
      style={revealStyles[variant]}
      initial={
        enter && !reducedMotion
          ? variant === "fade"
            ? { opacity: 0 }
            : { height: 0, opacity: 0, y: "var(--space-3)" }
          : false
      }
      animate={variant === "fade" ? { opacity: 1 } : { height: "auto", opacity: 1, y: 0 }}
      exit={
        variant === "fade"
          ? { opacity: 0 }
          : variant === "collapse-center"
            ? { height: 0, opacity: 0, y: 0 }
            : { height: 0, opacity: 0, y: "var(--space-3)" }
      }
      transition={{
        duration: reducedMotion ? 0 : motionDurationFromCSSVar("--motion-reveal", 280) / 1000,
        ease: "easeOut",
      }}
    >
      {variant === "collapse-center" ? <div className="shrink-0">{children}</div> : children}
    </motion.div>
  );
}
