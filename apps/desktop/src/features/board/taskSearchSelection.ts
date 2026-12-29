import { useCallback, useState } from "react";

import {
  type TaskSearchResult as SearchResult,
  useTaskSearchMemory,
  type TaskSearchMemorySelection,
} from "@/app-facade";
import { prefersReducedMotion } from "@/ui";

export type TaskSearchScrollRequest = Readonly<{
  behavior: "auto" | "smooth";
  key: string;
}>;

export function useTaskSearchSelection(
  projectID: string | null,
  displayedQuery: string | null,
  results: readonly SearchResult[],
) {
  const memory = useTaskSearchMemory();
  const selected = memory.selectionFor(projectID);
  const [scrollRequest, setScrollRequest] = useState<TaskSearchScrollRequest | null>(null);
  const activeKey = resolveActiveSearchResult(results, selected, projectID, displayedQuery);
  const select = useCallback(
    (key: string): void => {
      if (displayedQuery === null) {
        throw new Error("Task Search result selection requires a displayed query.");
      }
      const next = { key, projectID, query: displayedQuery };
      memory.rememberSelection(next);
    },
    [displayedQuery, memory, projectID],
  );
  const revealImmediately = useCallback(
    (key: string) => {
      setScrollRequest({ behavior: "auto", key });
    },
    [setScrollRequest],
  );
  const selectAndReveal = useCallback(
    (key: string): void => {
      select(key);
      setScrollRequest({ key, behavior: prefersReducedMotion() ? "auto" : "smooth" });
    },
    [select, setScrollRequest],
  );
  const revealActive = useCallback((): void => {
    if (activeKey !== null) {
      revealImmediately(activeKey);
    }
  }, [activeKey, revealImmediately]);
  return {
    activeKey,
    activeResult: results.find((result) => result.key === activeKey) ?? null,
    revealActive,
    revealImmediately,
    scrollRequest,
    select,
    selectAndReveal,
  };
}

export function adjacentSearchResult(
  results: readonly SearchResult[],
  activeKey: string | null,
  direction: -1 | 1,
): SearchResult | null {
  if (results.length === 0) {
    return null;
  }
  if (activeKey === null) {
    return results[0] ?? null;
  }
  const currentIndex = results.findIndex((result) => result.key === activeKey);
  if (currentIndex < 0) {
    return null;
  }
  const nextIndex = currentIndex + direction;
  if (nextIndex < 0 || nextIndex >= results.length) {
    return null;
  }
  return results[nextIndex] ?? null;
}

function resolveActiveSearchResult(
  results: readonly SearchResult[],
  selected: TaskSearchMemorySelection | null,
  projectID: string | null,
  displayedQuery: string | null,
): string | null {
  if (displayedQuery !== null && selected?.projectID === projectID && selected.query === displayedQuery) {
    return results.some((result) => result.key === selected.key) ? selected.key : (results[0]?.key ?? null);
  }
  return results[0]?.key ?? null;
}
