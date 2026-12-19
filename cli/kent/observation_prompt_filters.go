package main

import (
	"flag"

	promptpb "core/shared/protoapi/gen/kent/api/prompt"
)

type observationPromptFilters struct {
	ignoreQuestions bool
	ignoreApprovals bool
}

func registerObservationPromptFilterFlags(fs *flag.FlagSet) *observationPromptFilters {
	filters := &observationPromptFilters{}
	fs.BoolVar(&filters.ignoreQuestions, "ignore-questions", false, "exclude Questions from watch outcomes")
	fs.BoolVar(&filters.ignoreApprovals, "ignore-approvals", false, "exclude Session access Approvals from watch outcomes")
	return filters
}

func (filters observationPromptFilters) excludedKinds() []promptpb.ObservationPromptKind {
	var excluded []promptpb.ObservationPromptKind
	if filters.ignoreQuestions {
		excluded = append(excluded, promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_QUESTION)
	}
	if filters.ignoreApprovals {
		excluded = append(excluded, promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_APPROVAL)
	}
	return excluded
}
