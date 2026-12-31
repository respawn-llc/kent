import { useTranslation } from "react-i18next";

import { requestFailureMessage } from "@/app-facade";
import { Button } from "@/ui";
import { labelMutationErrorMessage } from "./labelChooserActions";
import { useTaskLabelAssignment } from "./taskLabelAssignmentContext";
import type { TaskLabelAssignmentData } from "./taskLabelAssignmentData";

export function TaskLabelAssignmentFeedback({
  assignment: suppliedAssignment,
}: Readonly<{ assignment?: TaskLabelAssignmentData | undefined }> = {}) {
  return suppliedAssignment === undefined ? (
    <ContextualFeedback />
  ) : (
    <AssignmentFeedback assignment={suppliedAssignment} />
  );
}

function ContextualFeedback() {
  return <AssignmentFeedback assignment={useTaskLabelAssignment()} />;
}

function AssignmentFeedback({ assignment }: Readonly<{ assignment: TaskLabelAssignmentData }>) {
  const { t } = useTranslation();
  return (
    <>
      {assignment.error === null ? null : (
        <FailureRow
          body={requestFailureMessage(assignment.error, t, t("app.requestFailure.generic"))}
          onRetry={assignment.retryLoad}
          title={t("labels.loadFailed")}
        />
      )}
      {assignment.failures.length === 0 ? null : (
        <div className="grid gap-[var(--space-1)]">
          {assignment.failures.map((failure) => (
            <FailureRow
              body={labelMutationErrorMessage(failure.error, t)}
              key={failure.labelID}
              onRetry={() => {
                assignment.retry(failure.labelID);
              }}
              title={t("labels.assignmentFailed")}
            />
          ))}
        </div>
      )}
    </>
  );
}

function FailureRow({ body, onRetry, title }: Readonly<{ body: string; onRetry(): void; title: string }>) {
  const { t } = useTranslation();
  return (
    <div
      className="flex min-w-0 flex-wrap items-center gap-[var(--space-1)] text-[var(--color-error)]"
      role="alert"
    >
      <span>{title}</span>
      <span className="min-w-0">{body}</span>
      <Button onClick={onRetry} variant="primary">
        {t("app.retry")}
      </Button>
    </div>
  );
}
