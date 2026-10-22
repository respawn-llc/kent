import { useMergeRefs } from "@floating-ui/react";
import { useAtomSet, useAtomValue } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as Effect from "effect/Effect";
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

export type OverlayHistoryPresentation = Readonly<{ kind: "dialog" }> | Readonly<{ kind: "menu" }>;

type PresentationRegistration = Readonly<{
  id: symbol;
  presentation: OverlayHistoryPresentation;
}>;

type OverlayHistoryChange =
  | Readonly<{ type: "register"; registration: PresentationRegistration }>
  | Readonly<{ type: "unregister"; id: symbol }>;

export type OverlayHistoryBoundary = Readonly<{
  presentations: Atom.Atom<readonly OverlayHistoryPresentation[]>;
  change: Atom.AtomResultFn<OverlayHistoryChange, void>;
}>;

const OverlayHistoryContext = createContext<OverlayHistoryBoundary | null>(null);
const menuHistoryPresentation: OverlayHistoryPresentation = { kind: "menu" };

export function OverlayHistoryProvider({ children }: Readonly<{ children: ReactNode }>) {
  const boundary = useMemo(() => createOverlayHistoryBoundary(), []);

  return <OverlayHistoryContext.Provider value={boundary}>{children}</OverlayHistoryContext.Provider>;
}

export function useOverlayHistoryBoundary(): OverlayHistoryBoundary {
  const boundary = useContext(OverlayHistoryContext);
  if (boundary === null) {
    throw new Error("Overlay history requires an OverlayHistoryProvider.");
  }
  return boundary;
}

export function useOverlayHistoryPresentations(): readonly OverlayHistoryPresentation[] {
  return useAtomValue(useOverlayHistoryBoundary().presentations);
}

export function useOverlayHistoryPresentation(presentation: OverlayHistoryPresentation | null): void {
  const boundary = useContext(OverlayHistoryContext);
  const change = useAtomSet(boundary?.change ?? inertOverlayHistoryChange, { mode: "value" });
  const id = useRef(Symbol("overlay-history-presentation"));

  useLayoutEffect(() => {
    if (boundary === null || presentation === null) {
      return undefined;
    }
    const registrationID = id.current;
    change({ type: "register", registration: { id: registrationID, presentation } });
    return () => {
      change({ type: "unregister", id: registrationID });
    };
  }, [boundary, change, presentation]);
}

export function useMenuHistoryPresentation(isPresented: boolean): void {
  useOverlayHistoryPresentation(isPresented ? menuHistoryPresentation : null);
}

export function useMenuHistoryPresentationRef<TElement extends HTMLElement>(
  forwardedRef: Ref<TElement> | undefined,
): RefCallback<TElement> | null {
  const boundary = useContext(OverlayHistoryContext);
  const change = useAtomSet(boundary?.change ?? inertOverlayHistoryChange, { mode: "value" });
  const id = useRef(Symbol("overlay-history-menu"));
  const presentationRef = useCallback<RefCallback<TElement>>(
    (element) => {
      if (element === null || boundary === null) {
        return;
      }
      change({ type: "register", registration: { id: id.current, presentation: menuHistoryPresentation } });
      return () => {
        change({ type: "unregister", id: id.current });
      };
    },
    [boundary, change],
  );
  return useMergeRefs([presentationRef, forwardedRef]);
}

const inertOverlayHistoryChange = Atom.fn<OverlayHistoryChange>()(() => Effect.void);

function createOverlayHistoryBoundary(): OverlayHistoryBoundary {
  const registrations = Atom.make<ReadonlyMap<symbol, OverlayHistoryPresentation>>(new Map());
  const presentations = Atom.make((get) => [...get(registrations).values()]);
  const change = Atom.fn<OverlayHistoryChange>()((update, get) =>
    Effect.sync(() => {
      const current = get(registrations);
      const next = new Map(current);
      if (update.type === "register") {
        next.set(update.registration.id, update.registration.presentation);
      } else {
        next.delete(update.id);
      }
      get.set(registrations, next);
    }),
  );
  return { presentations, change };
}
