import { useMergeRefs } from "@floating-ui/react";
import {
  createContext,
  useCallback,
  useContext,
  useLayoutEffect,
  useMemo,
  useRef,
  type Ref,
  type ReactNode,
  type RefCallback,
} from "react";

export type OverlayHistoryPresentation =
  | Readonly<{ kind: "dialog"; dismissible: true; close: () => void }>
  | Readonly<{ kind: "dialog"; dismissible: false }>
  | Readonly<{ kind: "menu" }>;

export type OverlayHistoryBoundary = Readonly<{
  current(): readonly OverlayHistoryPresentation[];
  register(presentation: OverlayHistoryPresentation): () => void;
}>;

const OverlayHistoryContext = createContext<OverlayHistoryBoundary | null>(null);
const menuHistoryPresentation: OverlayHistoryPresentation = { kind: "menu" };

export function OverlayHistoryProvider({ children }: Readonly<{ children: ReactNode }>) {
  const presentations = useRef(new Map<symbol, OverlayHistoryPresentation>());
  const boundary = useMemo<OverlayHistoryBoundary>(
    () => ({
      current: () => [...presentations.current.values()],
      register: (presentation) => {
        const key = Symbol();
        presentations.current.set(key, presentation);
        return () => {
          presentations.current.delete(key);
        };
      },
    }),
    [],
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
