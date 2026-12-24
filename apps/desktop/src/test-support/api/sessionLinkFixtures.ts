import { create, operationName } from "@app/server-api-contract";
import { SessionCategory } from "@app/server-api-contract/gen/kent/api/project/session_catalog_pb";
import { ProjectAvailability } from "@app/server-api-contract/gen/kent/api/project/project_pb";
import * as Runtime from "@app/server-api-contract/gen/kent/api/runtime/runtime_pb";
import { ReadService as SessionReadService } from "@app/server-api-contract/gen/kent/api/session/session_pb";

export function subagentSessionReadFixture(sessionID: string) {
  const mainViewMethod = SessionReadService.method.getMainView;
  return {
    route: {
      descriptor: mainViewMethod,
      result: create(mainViewMethod.output, {
        outcome: {
          case: "success",
          value: {
            mainView: {
              version: { epoch: sessionID, generation: 1n, sequence: 1n },
              status: {
                reviewerFrequency: "off",
                autoCompactionEnabled: true,
                questionsEnabled: true,
                thinkingLevel: "medium",
                compactionMode: "local",
                contextUsage: { usedTokens: 4, windowTokens: 100 },
              },
              session: {
                category: SessionCategory.SUBAGENT,
                sessionId: sessionID,
                executionTarget: {
                  workspaceName: "Workspace B",
                  workspaceRoot: "/workspace-b",
                  workspaceAvailability: ProjectAvailability.AVAILABLE,
                  cwdRelpath: ".",
                  effectiveWorkdir: "/workspace-b",
                },
              },
              activity: {
                state: Runtime.ActivityState.RUNTIME_ACTIVITY_REGISTERED_IDLE,
                reviewer: Runtime.ReviewerActivity.INACTIVE,
                queueAccepting: true,
              },
            },
          },
        },
      }),
    },
    hasMainViewRead(calls: readonly Readonly<{ sessionID: string; method: string }>[]): boolean {
      return calls.some(
        (call) => call.sessionID === sessionID && call.method === operationName(mainViewMethod),
      );
    },
  };
}
