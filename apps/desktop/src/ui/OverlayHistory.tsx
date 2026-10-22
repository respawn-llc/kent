import { useMergeRefs } from "@floating-ui/react";
import {
  createContext,
  useCallback,
  useContext,
  useLayoutEffect,
  useMemo,
  useRef,
  useSyncExternalStore,
  type Ref,
  type ReactNode,
  type RefCallback,
} from "react";

export type OverlayHistoryPresentation = Readonly<{ kind: "dialog" }> | Readonly<{ kind: "menu" }>;

export type OverlayHistoryBoundary = Readonly<{
  current(): readonly OverlayHistoryPresentation[];
  subscribe(listener: () => void): () => void;
  register(presentation: OverlayHistoryPresentation): () => void;
}>;

const OverlayHistoryContext = createContext<OverlayHistoryBoundary | null>(null);
const menuHistoryPresentation: OverlayHistoryPresentation = { kind: "menu" };

export function OverlayHistoryProvider({ children }: Readonly<{ children: ReactNode }>) {
  const presentations = useRef(new Map<symbol, OverlayHistoryPresentation>());
  const snapshot = useRef<readonly OverlayHistoryPresentation[]>([]);
  const listeners = useRef(new Set<() => void>());
  const publishOverlayHistory = useCallback(() => {
    snapshot.current = [...presentations.current.values()];
    for (const listener of listeners.current) {
      listener();
    }
  }, []);
  const boundary = useMemo<OverlayHistoryBoundary>(
    () => ({
      current: () => snapshot.current,
      subscribe: (listener) => {
        listeners.current.add(listener);
        return () => {
          listeners.current.delete(listener);
        };
      },
      register: (presentation) => {
        const key = Symbol();
        presentations.current.set(key, presentation);
        publishOverlayHistory();
        return () => {
          presentations.current.delete(key);
          publishOverlayHistory();
        };
      },
    }),
    [publishOverlayHistory],
  );

  return <OverlayHistoryContext.Provider value={boundary}>{children}</OverlayHistoryContext.Provider>;
}

export function useOverlayHistoryBoundary(): OverlayHistoryBoundary {
  const boundary = useContext(OverlayHistoryContext);
  if (boundary === null) {
    throw new Error("Overlay history requires an OverlayHistoryProvider.");
  }
  return boundary;
}

export function useOverlayHistorySnapshot(): readonly OverlayHistoryPresentation[] {
  const boundary = useOverlayHistoryBoundary();
  return useSyncExternalStore(boundary.subscribe, boundary.current, boundary.current);
}

export function useOverlayHistoryPresentation(presentation: OverlayHistoryPresentation | null): void {
  const boundary = useContext(OverlayHistoryContext);
  useLayoutEffect(() => {
    if (boundary === null || presentation === null) {
      return undefined;
    }
    return boundary.register(presentation);
  }, [boundary, presentation]);
}

export function useMenuHistoryPresentation(isPresented: boolean): void {
  useOverlayHistoryPresentation(isPresented ? menuHistoryPresentation : null);
}

export function useMenuHistoryPresentationRef<TElement extends HTMLElement>(
  forwardedRef: Ref<TElement> | undefined,
): RefCallback<TElement> | null {
  const boundary = useContext(OverlayHistoryContext);
  const presentationRef = useCallback<RefCallback<TElement>>(
    (element) => {
      if (element === null) {
        return;
      }
      return boundary?.register(menuHistoryPresentation);
    },
    [boundary],
  );
  return useMergeRefs([presentationRef, forwardedRef]);
}
