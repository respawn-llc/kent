import { Circle, CircleAlert, CircleDashed, CircleHelp, CircleStop, Shield } from "lucide-react";

import type { SessionCatalogStatus } from "@/api";
import { Spinner } from "@/ui";

export function SessionCatalogStatusIcon({ status }: Readonly<{ status: SessionCatalogStatus }>) {
  switch (status) {
    case "working":
      return <Spinner className="size-[15px] shrink-0" size="sm" strokeWidth={2} />;
    case "compacting":
      return <CompactingIcon />;
    case "waiting_for_question":
      return (
        <CircleHelp
          aria-hidden="true"
          className="shrink-0 text-[var(--color-primary)]"
          size={15}
          strokeWidth={1.8}
        />
      );
    case "waiting_for_approval":
      return (
        <Shield
          aria-hidden="true"
          className="shrink-0 text-[var(--color-secondary)]"
          size={15}
          strokeWidth={1.8}
        />
      );
    case "error":
      return (
        <CircleAlert
          aria-hidden="true"
          className="shrink-0 text-[var(--color-error)]"
          size={15}
          strokeWidth={1.8}
        />
      );
    case "stopped":
      return (
        <CircleStop
          aria-hidden="true"
          className="shrink-0 text-[var(--color-error)]"
          size={15}
          strokeWidth={1.8}
        />
      );
    case "idle":
      return (
        <Circle
          aria-hidden="true"
          className="shrink-0 text-[var(--color-muted)]"
          size={15}
          strokeWidth={1.8}
        />
      );
  }
}

function CompactingIcon() {
  return (
    <span className="relative inline-grid size-[15px] shrink-0 place-items-center text-[var(--color-primary)]">
      <CircleDashed aria-hidden="true" className="motion-safe:animate-spin" size={15} strokeWidth={1.8} />
      <span aria-hidden="true" className="absolute size-1 rounded-full bg-current" />
    </span>
  );
}
