package workflowview

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"core/server/metadata/sqlitegen"
	"core/server/workflowstore"
	"core/shared/protoapi"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
)

type workflowTaskLabelFilterQueryArgs struct {
	kind                 string
	mode                 sql.NullString
	labelIDsJSON         string
	excludedLabelIDsJSON string
}

func resolveWorkflowTaskLabelFilter(
	ctx context.Context,
	queries *sqlitegen.Queries,
	projectID string,
	filter *taskpb.LabelFilter,
) (workflowTaskLabelFilterQueryArgs, error) {
	args := workflowTaskLabelFilterQueryArgs{}
	labelIDs, excludedLabelIDs := []string{}, []string{}
	switch selected := filter.GetFilter().(type) {
	case *taskpb.LabelFilter_None:
		args.kind = "none"
	case *taskpb.LabelFilter_Unlabeled:
		args.kind = "unlabeled"
	case *taskpb.LabelFilter_Named:
		args.kind = "named"
		args.mode = sql.NullString{String: protoapi.TaskLabelFilterMode.FromProto(selected.Named.Mode), Valid: true}
		labelIDs = append(labelIDs, selected.Named.LabelIds...)
		excludedLabelIDs = append(excludedLabelIDs, selected.Named.ExcludedLabelIds...)
		slices.Sort(labelIDs)
		slices.Sort(excludedLabelIDs)
		allLabelIDs := append(append([]string{}, labelIDs...), excludedLabelIDs...)
		slices.Sort(allLabelIDs)
		if err := workflowstore.ValidateLabelReferences(ctx, queries, projectID, nil, allLabelIDs); err != nil {
			return workflowTaskLabelFilterQueryArgs{}, err
		}
	}
	included, err := json.Marshal(labelIDs)
	if err != nil {
		return workflowTaskLabelFilterQueryArgs{}, err
	}
	excluded, err := json.Marshal(excludedLabelIDs)
	if err != nil {
		return workflowTaskLabelFilterQueryArgs{}, err
	}
	args.labelIDsJSON = string(included)
	args.excludedLabelIDsJSON = string(excluded)
	return args, nil
}
