import { MutationObserver, type QueryClient } from "@tanstack/react-query";
import type { TFunction } from "i18next";
import { isProjectMissingError, type ApiService, type WorkflowRecord } from "@/api";
import { queryAction, queryKeys, requestFailureMessage, type StatusController } from "@/app-facade";

export type WorkflowCreateResult = Readonly<{
  workflow: WorkflowRecord;
}>;

type Submission = Readonly<{
  name: string;
  description: string;
  onCreated(result: WorkflowCreateResult): void;
  onProjectMissing?: (() => void) | undefined;
}>;

export function createWorkflowCreateModel({
  api,
  client,
  projectID,
  push,
  t,
}: Readonly<{
  api: ApiService;
  client: QueryClient;
  projectID: string | undefined;
  push: StatusController["push"];
  t: TFunction;
}>) {
  return queryAction(
    new MutationObserver(client, {
      mutationFn: async ({ name, description }: Submission): Promise<WorkflowCreateResult> => {
        const input = { name, description };
        if (projectID === undefined) return { workflow: await api.createWorkflow(input) };
        return api.createAndLinkWorkflowToProject({ ...input, projectID });
      },
      onSuccess: async (result, submission) => {
        await client.invalidateQueries({ queryKey: queryKeys.allWorkflows });
        if (projectID !== undefined) {
          await client.invalidateQueries({ queryKey: queryKeys.allProjectWorkflowLinks });
          await client.invalidateQueries({ queryKey: queryKeys.allBoards });
        }
        submission.onCreated(result);
      },
      onError: (error, submission) => {
        push({
          id: "workflow-create-error",
          tone: "danger",
          title: t("workflowLibrary.createFailed"),
          body: requestFailureMessage(error, t, t("app.requestFailure.generic")),
        });
        if (isProjectMissingError(error)) submission.onProjectMissing?.();
      },
    }),
  );
}
