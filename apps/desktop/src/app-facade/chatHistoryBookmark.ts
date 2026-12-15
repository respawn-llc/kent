import { useLocation, useRouter } from "@tanstack/react-router";
import { useLayoutEffect, useRef, useState } from "react";
import { resolveChatHistorySessionID, sessionChatHistoryStateSchema } from "./sessionChatHistory";

export function useChatHistoryBookmark(projectID: string, routeSessionID: string | null) {
  const { history } = useRouter();
  const { state } = useLocation();
  const { __TSR_index: index, __TSR_key: key } = state;
  const [openingSessionID] = useState(() => resolveChatHistorySessionID(state, projectID, routeSessionID));
  const expected = useRef<Pick<typeof history.location, "href" | "state"> | null>(null);
  useLayoutEffect(() => {
    // The mounted chat can outlive a history entry when navigation targets the same Session.
    const location = history.location;
    if (location.state.__TSR_index === index && location.state.__TSR_key === key) {
      expected.current = location;
    }
  }, [history, index, key]);
  return {
    sessionID: openingSessionID,
    delivered: (sessionID: string) => {
      const location = history.location;
      const entry = expected.current;
      if (
        entry === null ||
        location.href !== entry.href ||
        location.state.__TSR_index !== entry.state.__TSR_index ||
        location.state.__TSR_key !== entry.state.__TSR_key
      )
        return;
      const state = sessionChatHistoryStateSchema.parse(location.state);
      const metadata = state.sessionChat;
      history.replace(
        location.href,
        {
          ...state,
          sessionChat: {
            projectID,
            catalogOrigin: metadata?.catalogOrigin ?? null,
            deliveredSessionID: sessionID,
          },
        },
        { ignoreBlocker: true },
      );
      expected.current = history.location;
    },
  };
}
