import { useLocation, useRouter } from "@tanstack/react-router";
import { useLayoutEffect, useRef, useState } from "react";
import { displayedChatSessionID, sessionChatHistoryStateSchema } from "./sessionChatHistory";

export function useChatHistoryBookmark(projectID: string, routeSessionID: string | null) {
  const { history } = useRouter();
  const { state } = useLocation();
  const { __TSR_index: index, __TSR_key: key } = state;
  const effectiveSession = displayedChatSessionID(state, projectID, routeSessionID);
  const [opening, setOpening] = useState({
    index,
    effectiveSession,
    openingSession: effectiveSession,
    generation: 0,
  });
  if (opening.index !== index || opening.effectiveSession !== effectiveSession) {
    // In-place delivery replaces the bookmark and keeps the model that adopted
    // the Session. Navigation to another position can open a different model.
    const retargeted =
      routeSessionID !== null && opening.index !== index && opening.effectiveSession !== effectiveSession;
    setOpening({
      index,
      effectiveSession,
      openingSession: retargeted ? effectiveSession : opening.openingSession,
      generation: opening.generation + (retargeted ? 1 : 0),
    });
  }
  const generation = opening.generation;
  const expected = useRef<Readonly<{ location: typeof history.location; generation: number }> | null>(null);
  useLayoutEffect(() => {
    // The mounted chat can outlive a history entry when navigation targets the same Session.
    const location = history.location;
    if (location.state.__TSR_index === index && location.state.__TSR_key === key) {
      expected.current = { location, generation };
    }
  }, [history, index, key, generation]);
  return {
    generation,
    sessionID: opening.openingSession,
    delivered: (sessionID: string) => {
      const location = history.location;
      const entry = expected.current;
      if (
        entry?.generation !== generation ||
        location.href !== entry.location.href ||
        location.state.__TSR_index !== entry.location.state.__TSR_index ||
        location.state.__TSR_key !== entry.location.state.__TSR_key
      )
        return;
      const state = sessionChatHistoryStateSchema.parse(location.state);
      const metadata = state.sessionChat?.projectID === projectID ? state.sessionChat : null;
      history.replace(
        location.href,
        {
          ...state,
          sessionChat: {
            ...metadata,
            projectID,
            catalogOrigin: metadata?.catalogOrigin ?? null,
            deliveredSessionID: sessionID,
          },
        },
        { ignoreBlocker: true },
      );
      expected.current = { location: history.location, generation };
    },
  };
}
