import { useMergeRefs } from "@floating-ui/react";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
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

type SurfaceAction =
  | Readonly<{ type: "registerProtected"; id: symbol; element: HTMLElement }>
  | Readonly<{ type: "registerSidebar"; id: symbol; element: HTMLElement; closeAvailable: boolean }>
  | Readonly<{ type: "unregister"; id: symbol }>;

type SurfaceEntry =
  | Readonly<{
      role: "protected";
      element: HTMLElement;
      bounds: HistoryGestureSurfaceBounds;
    }>
  | Readonly<{
      role: "sidebar";
      element: HTMLElement;
      bounds: HistoryGestureSurfaceBounds;
      closeAvailable: boolean;
    }>;

type SurfaceRegistration = ReadonlyMap<symbol, SurfaceEntry>;

export type HistoryGestureSidebarBounds = Readonly<{
  bounds: HistoryGestureSurfaceBounds;
  closeAvailable: boolean;
}>;

export type HistoryGestureSurfaceBoundary = Readonly<{
  bounds: Atom.Atom<readonly HistoryGestureSurfaceBounds[]>;
  elements: Atom.Atom<readonly HTMLElement[]>;
  sidebar: Atom.Atom<HistoryGestureSidebarBounds | null>;
  change: Atom.AtomResultFn<SurfaceAction, void>;
  refresh: Atom.AtomResultFn<undefined, void>;
}>;

const HistoryGestureSurfaceContext = createContext<HistoryGestureSurfaceBoundary | null>(null);
const inertSurfaceChange = Atom.fn<SurfaceAction>()(() => Effect.void);

export function HistoryGestureSurfaceProvider({ children }: Readonly<{ children: ReactNode }>) {
  const model = useMemo(() => createHistoryGestureSurfaceBoundary(), []);
  const elements = useAtomValue(model.elements);
  const updateBounds = useAtomSet(model.refresh, { mode: "value" });
  const refresh = useCallback(() => {
    updateBounds(undefined);
  }, [updateBounds]);

  useEffect(() => {
    if (typeof ResizeObserver === "undefined") {
      window.addEventListener("resize", refresh);
      window.addEventListener("scroll", refresh, true);
      return () => {
        window.removeEventListener("resize", refresh);
        window.removeEventListener("scroll", refresh, true);
      };
    }

    const observer = new ResizeObserver(refresh);
    for (const element of elements) {
      observer.observe(element);
    }
    window.addEventListener("resize", refresh);
    window.addEventListener("scroll", refresh, true);
    return () => {
      window.removeEventListener("resize", refresh);
      window.removeEventListener("scroll", refresh, true);
      observer.disconnect();
    };
  }, [elements, refresh]);

  return (
    <HistoryGestureSurfaceContext.Provider value={model}>{children}</HistoryGestureSurfaceContext.Provider>
  );
}

export function useHistoryGestureSurfaceBoundary(): HistoryGestureSurfaceBoundary {
  const boundary = useContext(HistoryGestureSurfaceContext);
  if (boundary === null) {
    throw new Error("History gesture surfaces require a HistoryGestureSurfaceProvider.");
  }
  return boundary;
}

export function useHistoryGestureSurfaceBounds(): readonly HistoryGestureSurfaceBounds[] {
  return useAtomValue(useHistoryGestureSurfaceBoundary().bounds);
}

export function useHistoryGestureSidebar(): HistoryGestureSidebarBounds | null {
  return useAtomValue(useHistoryGestureSurfaceBoundary().sidebar);
}

export function useHistoryGestureSurfaceRef<TElement extends HTMLElement>(
  forwardedRef?: Ref<TElement>,
): RefCallback<TElement> {
  return useRegisteredHistoryGestureRef("protected", false, forwardedRef);
}

export function useHistoryGestureSidebarRef<TElement extends HTMLElement>(
  closeAvailable: boolean,
  forwardedRef?: Ref<TElement>,
): RefCallback<TElement> {
  return useRegisteredHistoryGestureRef("sidebar", closeAvailable, forwardedRef);
}

function useRegisteredHistoryGestureRef<TElement extends HTMLElement>(
  role: "protected" | "sidebar",
  closeAvailable: boolean,
  forwardedRef?: Ref<TElement>,
): RefCallback<TElement> {
  const boundary = useContext(HistoryGestureSurfaceContext);
  const change = useAtomSet(boundary?.change ?? inertSurfaceChange, { mode: "value" });
  const id = useRef(Symbol("history-gesture-surface"));
  const surfaceRef = useCallback<RefCallback<TElement>>(
    (element) => {
      if (element === null || boundary === null) {
        return;
      }
      change(
        role === "protected"
          ? { type: "registerProtected", id: id.current, element }
          : { type: "registerSidebar", id: id.current, element, closeAvailable },
      );
      return () => {
        change({ type: "unregister", id: id.current });
      };
    },
    [boundary, change, closeAvailable, role],
  );
  return useMergeRefs([surfaceRef, forwardedRef]) ?? surfaceRef;
}

function createHistoryGestureSurfaceBoundary(): HistoryGestureSurfaceBoundary {
  const registrations = Atom.make<SurfaceRegistration>(new Map());
  const elements = Atom.make((get) => [...get(registrations).values()].map((entry) => entry.element)).pipe(
    Atom.withEquality(sameElements),
  );
  const bounds = Atom.make((get) =>
    [...get(registrations).values()]
      .filter((entry) => entry.role === "protected")
      .map((entry) => entry.bounds)
      .filter((rect) => rect.width > 0 && rect.height > 0),
  );
  const sidebar = Atom.make<HistoryGestureSidebarBounds | null>((get) => {
    const entry = [...get(registrations).values()].find((registration) => registration.role === "sidebar");
    if (entry === undefined || entry.bounds.width <= 0 || entry.bounds.height <= 0) {
      return null;
    }
    return {
      bounds: entry.bounds,
      closeAvailable: entry.closeAvailable,
    };
  });
  const change = Atom.fn<SurfaceAction>()((action, get) =>
    Effect.sync(() => {
      const next = new Map(get(registrations));
      switch (action.type) {
        case "registerProtected":
          next.set(action.id, {
            role: "protected",
            element: action.element,
            bounds: measureBounds(action.element),
          });
          break;
        case "registerSidebar":
          next.set(action.id, {
            role: "sidebar",
            element: action.element,
            bounds: measureBounds(action.element),
            closeAvailable: action.closeAvailable,
          });
          break;
        case "unregister":
          next.delete(action.id);
          break;
      }
      get.set(registrations, next);
    }),
  );
  const refresh = Atom.fn<undefined>()((_, get) =>
    Effect.sync(() => {
      const current = get(registrations);
      const next = new Map<symbol, SurfaceEntry>();
      let changed = false;
      for (const [id, entry] of current) {
        const bounds = measureBounds(entry.element);
        next.set(id, { ...entry, bounds });
        changed ||= !sameBounds(entry.bounds, bounds);
      }
      if (changed) {
        get.set(registrations, next);
      }
    }),
  );
  return { bounds, elements, sidebar, change, refresh };
}

function measureBounds(element: HTMLElement): HistoryGestureSurfaceBounds {
  const rect = element.getBoundingClientRect();
  return {
    x: rect.x,
    y: rect.y,
    width: rect.width,
    height: rect.height,
  };
}

function sameBounds(current: HistoryGestureSurfaceBounds, next: HistoryGestureSurfaceBounds): boolean {
  return (
    current.x === next.x &&
    current.y === next.y &&
    current.width === next.width &&
    current.height === next.height
  );
}

function sameElements(current: readonly HTMLElement[], next: readonly HTMLElement[]): boolean {
  return current.length === next.length && current.every((element, index) => element === next[index]);
}
