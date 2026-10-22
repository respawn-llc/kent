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
  type RefCallback,
  type ReactNode,
} from "react";

export type HistoryGestureSurfaceBounds = Readonly<{
  x: number;
  y: number;
  width: number;
  height: number;
}>;

export type HistoryGestureSurfaceBoundary = Readonly<{
  current(): readonly HistoryGestureSurfaceBounds[];
  subscribe(listener: () => void): () => void;
  register(element: HTMLElement): () => void;
  refresh(): void;
}>;

const HistoryGestureSurfaceContext = createContext<HistoryGestureSurfaceBoundary | null>(null);

export function HistoryGestureSurfaceProvider({ children }: Readonly<{ children: ReactNode }>) {
  const elements = useRef(new Set<HTMLElement>());
  const resizeObserver = useRef<ResizeObserver | null>(null);
  const snapshot = useRef<readonly HistoryGestureSurfaceBounds[]>([]);
  const listeners = useRef(new Set<() => void>());
  const publish = useCallback(() => {
    const next = [...elements.current]
      .map((element) => {
        const bounds = element.getBoundingClientRect();
        return {
          x: bounds.x,
          y: bounds.y,
          width: bounds.width,
          height: bounds.height,
        } satisfies HistoryGestureSurfaceBounds;
      })
      .filter((bounds) => bounds.width > 0 && bounds.height > 0);
    if (sameBounds(snapshot.current, next)) {
      return;
    }
    snapshot.current = next;
    for (const listener of listeners.current) {
      listener();
    }
  }, []);
  const boundary = useMemo<HistoryGestureSurfaceBoundary>(
    () => ({
      current: () => snapshot.current,
      subscribe: (listener) => {
        listeners.current.add(listener);
        return () => {
          listeners.current.delete(listener);
        };
      },
      register: (element) => {
        elements.current.add(element);
        resizeObserver.current?.observe(element);
        publish();
        return () => {
          resizeObserver.current?.unobserve(element);
          elements.current.delete(element);
          publish();
        };
      },
      refresh: publish,
    }),
    [publish],
  );

  useLayoutEffect(() => {
    if (typeof ResizeObserver !== "undefined") {
      resizeObserver.current = new ResizeObserver(publish);
      for (const element of elements.current) {
        resizeObserver.current.observe(element);
      }
    }
    window.addEventListener("resize", publish);
    window.addEventListener("scroll", publish, true);
    return () => {
      window.removeEventListener("resize", publish);
      window.removeEventListener("scroll", publish, true);
      resizeObserver.current?.disconnect();
      resizeObserver.current = null;
    };
  }, [publish]);

  return (
    <HistoryGestureSurfaceContext.Provider value={boundary}>{children}</HistoryGestureSurfaceContext.Provider>
  );
}

export function useHistoryGestureSurfaceBoundary(): HistoryGestureSurfaceBoundary {
  const boundary = useContext(HistoryGestureSurfaceContext);
  if (boundary === null) {
    throw new Error("History gesture surfaces require a HistoryGestureSurfaceProvider.");
  }
  return boundary;
}

export function useHistoryGestureSurfaceSnapshot(): readonly HistoryGestureSurfaceBounds[] {
  const boundary = useHistoryGestureSurfaceBoundary();
  return useSyncExternalStore(boundary.subscribe, boundary.current, boundary.current);
}

export function useHistoryGestureSurfaceRef<TElement extends HTMLElement>(
  forwardedRef?: Ref<TElement>,
): RefCallback<TElement> {
  const boundary = useContext(HistoryGestureSurfaceContext);
  const surfaceRef = useCallback<RefCallback<TElement>>(
    (element) => {
      if (element === null || boundary === null) {
        return;
      }
      return boundary.register(element);
    },
    [boundary],
  );
  return useMergeRefs([surfaceRef, forwardedRef]) ?? surfaceRef;
}

function sameBounds(
  current: readonly HistoryGestureSurfaceBounds[],
  next: readonly HistoryGestureSurfaceBounds[],
): boolean {
  return (
    current.length === next.length &&
    current.every((bounds, index) => {
      const candidate = next[index];
      return (
        candidate?.x === bounds.x &&
        candidate.y === bounds.y &&
        candidate.width === bounds.width &&
        candidate.height === bounds.height
      );
    })
  );
}
