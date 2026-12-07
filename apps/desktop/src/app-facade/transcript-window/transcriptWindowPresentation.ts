import { present } from "./live";
import { thinkingStatus } from "./thinkingStatus";
import type { CommittedRow } from "./types";
import type { State } from "./transcriptWindowState";

function showsLiveRows(state: State): boolean {
  const tail = state.segments.at(-1);
  return tail !== undefined && !tail.hasMoreBelow;
}

function showsLiveActivity(state: State): boolean {
  return (
    showsLiveRows(state) &&
    (state.lifecycle?.kind !== "stage" || state.lifecycle.presentation === "continuous-live")
  );
}

export function project(state: State, admitted: readonly CommittedRow[] = []): State {
  const latestStatus =
    state.activity?.State === "awaiting_prompt" ||
    state.activity?.ActiveStep?.StepID !== state.latestStatus?.StepID
      ? null
      : state.latestStatus;
  const live = showsLiveActivity(state);
  const presentation = present(
    {
      segments: state.segments,
      provisional: state.provisional,
      showLiveActivity: live,
    },
    state.snapshot.items,
    admitted,
  );
  return {
    ...state,
    latestStatus,
    provisional: presentation.provisional,
    snapshot: {
      ...state.snapshot,
      showsLive: live,
      items: presentation.items,
      activeAssistants: presentation.provisional.filter((item) => item.kind === "assistant"),
      thinkingStatus: live ? thinkingStatus(state.activity, latestStatus) : null,
      latestReloadPending: state.pendingLatest !== null,
    },
  };
}
