package session

import (
	"slices"

	"core/shared/config"
	"core/shared/toolspec"
)

type RetainedToolSelection struct {
	Tools []toolspec.ID `json:"tools"`
}

// AdoptToolSelection reports whether this call committed the Session's first explicit list.
func (s *Store) AdoptToolSelection(selection *config.ToolSelection) (bool, error) {
	if selection == nil {
		return false, nil
	}
	if err := selection.Validate(); err != nil {
		return false, err
	}
	receipt, err := s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		if meta.RetainedToolSelection != nil {
			return metadataUnchanged, nil
		}
		meta.RetainedToolSelection = &RetainedToolSelection{Tools: slices.Clone(selection.Tools)}
		return persistMetadata, nil
	})
	return receipt.Committed, err
}

func ValidateRetainedToolSelection(selection *RetainedToolSelection) error {
	if selection == nil {
		return nil
	}
	return config.ValidateToolSelectionIDs(selection.Tools)
}
