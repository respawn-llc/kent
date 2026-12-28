import { ChevronRight } from "lucide-react";
import {
  animate,
  AnimatePresence,
  motion,
  useIsPresent,
  useMotionValue,
  type AnimationPlaybackControls,
} from "motion/react";
import { useId, useLayoutEffect, useRef, useState, type ReactNode } from "react";

import { cx } from "./classes";
import { motionDurationFromCSSVar, useReducedMotion } from "./motion";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "./radix/collapsible";
import "./TranscriptDisclosure.css";

export type TranscriptDisclosureIconTone = "neutral" | "warning" | "error" | "success";
export type TranscriptDisclosureSummaryMode = "single-line" | "multiline";

export type TranscriptDisclosureProps = Readonly<{
  actions?: ReactNode;
  body: ReactNode;
  collapseLabel: string;
  defaultExpanded: boolean;
  expandLabel: string;
  icon: ReactNode;
  iconTone?: TranscriptDisclosureIconTone | undefined;
  liveStatus?: ReactNode;
  summaryMode?: TranscriptDisclosureSummaryMode | undefined;
  typeLabel?: ReactNode;
  textTone?: "primary" | "secondary";
}> &
  (
    | Readonly<{ summary: ReactNode; renderSummary?: never }>
    | Readonly<{ summary?: never; renderSummary: (expanded: boolean) => ReactNode }>
  );

const iconToneClassNames: Readonly<Record<TranscriptDisclosureIconTone, string>> = {
  neutral: "transcript-disclosure-icon--neutral",
  warning: "transcript-disclosure-icon--warning",
  error: "transcript-disclosure-icon--error",
  success: "transcript-disclosure-icon--success",
};

export function TranscriptDisclosure({
  actions,
  body,
  collapseLabel,
  defaultExpanded,
  expandLabel,
  icon,
  iconTone = "neutral",
  liveStatus,
  summary,
  renderSummary,
  summaryMode = "single-line",
  typeLabel,
  textTone = "primary",
}: TranscriptDisclosureProps) {
  const bodyId = `transcript-disclosure-body-${useId()}`;
  const [expanded, setExpanded] = useState(defaultExpanded);
  const [initiallyExpanded, setInitiallyExpanded] = useState(defaultExpanded);

  // Adapted from Vercel AI Elements Reasoning (Apache-2.0):
  // https://github.com/vercel/ai-elements. Expansion is exclusively manual in Kent.
  return (
    <Collapsible
      open={expanded}
      onOpenChange={(open) => {
        setExpanded(open);
        setInitiallyExpanded(false);
      }}
      data-transcript-collapsed={!expanded}
      className={cx(
        "transcript-disclosure-shell group/transcript-disclosure relative w-full bg-transparent",
        textTone === "secondary" ? "text-[var(--color-muted)]" : "text-[var(--color-on-background)]",
      )}
    >
      <TranscriptDisclosureHeader
        actions={actions}
        bodyId={bodyId}
        collapseLabel={collapseLabel}
        expanded={expanded}
        expandLabel={expandLabel}
        icon={icon}
        iconTone={iconTone}
        liveStatus={liveStatus}
        summary={renderSummary === undefined ? summary : renderSummary(expanded)}
        summaryMode={summaryMode}
        typeLabel={typeLabel}
      />
      <AnimatePresence initial={false}>
        {expanded ? (
          <DisclosureBody bodyId={bodyId} initiallyExpanded={initiallyExpanded} key="body">
            {body}
          </DisclosureBody>
        ) : null}
      </AnimatePresence>
    </Collapsible>
  );
}

function DisclosureBody({
  bodyId,
  children,
  initiallyExpanded,
}: Readonly<{ bodyId: string; children: ReactNode; initiallyExpanded: boolean }>) {
  const present = useIsPresent();
  const reducedMotion = useReducedMotion();
  const content = useRef<HTMLDivElement>(null);
  const height = useMotionValue<number | string>(initiallyExpanded || reducedMotion ? "auto" : 0);
  const opacity = useMotionValue(initiallyExpanded || reducedMotion ? 1 : 0);
  // Motion drives height in JavaScript, so keep its playback handle for immediate settlement.
  const heightAnimation = useRef<AnimationPlaybackControls | null>(null);
  useLayoutEffect(() => {
    const currentHeight = height.get();
    heightAnimation.current?.stop();
    heightAnimation.current = null;
    if (reducedMotion) {
      opacity.stop();
      height.set(present ? "auto" : 0);
      opacity.set(present ? 1 : 0);
      return;
    }
    if (!present && content.current !== null) {
      const startingHeight = currentHeight === "auto" ? content.current.offsetHeight : currentHeight;
      height.set(startingHeight);
      const animation = animate(height, 0, {
        duration: motionDurationFromCSSVar("--motion-fast", 140) / 1000,
      });
      heightAnimation.current = animation;
      return () => {
        animation.stop();
        if (heightAnimation.current === animation) heightAnimation.current = null;
      };
    }
    if (!present || initiallyExpanded || currentHeight === "auto" || content.current === null) return;
    const animation = animate(height, content.current.offsetHeight, {
      duration: motionDurationFromCSSVar("--motion-fast", 140) / 1000,
      onComplete: () => {
        height.set("auto");
      },
    });
    heightAnimation.current = animation;
    return () => {
      animation.stop();
      if (heightAnimation.current === animation) heightAnimation.current = null;
    };
  }, [height, initiallyExpanded, opacity, present, reducedMotion]);
  if (reducedMotion && !present) return null;
  return (
    <CollapsibleContent forceMount asChild id={bodyId}>
      <motion.div
        aria-hidden={present ? undefined : true}
        inert={present ? undefined : true}
        className="overflow-hidden"
        style={{ height, opacity }}
        initial={initiallyExpanded || reducedMotion ? false : { opacity: 0 }}
        animate={{ opacity: 1 }}
        exit={{ opacity: 0 }}
        transition={{ duration: reducedMotion ? 0 : motionDurationFromCSSVar("--motion-fast", 140) / 1000 }}
      >
        <div className="min-w-0 px-[var(--space-2)] pb-[var(--space-2)] text-sm" ref={content}>
          {children}
        </div>
      </motion.div>
    </CollapsibleContent>
  );
}

function TranscriptDisclosureHeader({
  actions,
  bodyId,
  collapseLabel,
  expanded,
  expandLabel,
  icon,
  iconTone,
  liveStatus,
  summary,
  summaryMode,
  typeLabel,
}: Readonly<{
  actions?: ReactNode;
  bodyId: string;
  collapseLabel: string;
  expanded: boolean;
  expandLabel: string;
  icon: ReactNode;
  iconTone: TranscriptDisclosureIconTone;
  liveStatus?: ReactNode;
  summary: ReactNode;
  summaryMode: TranscriptDisclosureSummaryMode;
  typeLabel?: ReactNode;
}>) {
  return (
    <header
      className={cx(
        "relative grid min-h-[var(--space-6)] gap-[var(--space-2)] px-[var(--space-2)]",
        typeLabel === undefined
          ? "grid-cols-[auto_minmax(0,1fr)_auto_auto]"
          : "grid-cols-[auto_auto_minmax(0,1fr)_auto_auto]",
        expanded && "py-[var(--space-1)]",
        summaryMode === "multiline" ? "items-start" : "items-center",
      )}
    >
      <CollapsibleTrigger
        aria-controls={bodyId}
        aria-expanded={expanded}
        aria-label={expanded ? collapseLabel : expandLabel}
        className="absolute inset-0 z-0 rounded-[var(--radius-s)] bg-transparent text-left outline-none focus-visible:ring-[2px] focus-visible:ring-[color-mix(in_srgb,var(--color-primary)_55%,transparent)] focus-visible:ring-offset-[-1px]"
        type="button"
      />
      <span
        aria-hidden="true"
        className={cx(
          "pointer-events-none relative z-0 grid size-5 shrink-0 place-items-center",
          iconToneClassNames[iconTone],
        )}
      >
        {icon}
      </span>
      {typeLabel !== undefined && (
        <span className="pointer-events-none relative z-0 min-w-0 truncate text-xs font-medium text-[var(--color-muted)]">
          {typeLabel}
        </span>
      )}
      <div
        className={cx(
          "pointer-events-none relative z-0 min-w-0 text-left text-sm",
          summaryMode === "multiline" ? "transcript-disclosure-summary--multiline" : "truncate",
        )}
      >
        {summary}
      </div>
      <div className="pointer-events-none relative z-10 flex min-w-0 items-center justify-end gap-[var(--space-1)]">
        {liveStatus === undefined ? null : (
          <div className="pointer-events-auto flex min-w-0 items-center">{liveStatus}</div>
        )}
        {expanded && actions !== undefined ? (
          <div className="pointer-events-auto flex items-center">{actions}</div>
        ) : null}
      </div>
      <ChevronRight
        aria-hidden="true"
        className={cx(
          "transcript-disclosure-chevron pointer-events-none relative z-0 size-4 shrink-0 text-[var(--color-muted)]",
          expanded ? "rotate-90" : undefined,
        )}
      />
    </header>
  );
}
