package runtimeids

import (
	"database/sql/driver"
	"fmt"
)

// WorkflowID is the canonical UUIDv4 identity of a Workflow.
type WorkflowID struct {
	uuidv4Value
}

func WorkflowIDFromProto(raw string) (WorkflowID, error) {
	id, err := uuidv4ValueFromProto(raw)
	return WorkflowID{uuidv4Value: id}, err
}

// ParseWorkflowID accepts only the exact lower-case canonical UUIDv4 text form.
func ParseWorkflowID(raw string) (WorkflowID, error) {
	id, err := parseCanonicalUUIDv4Value(raw, "workflow_id")
	return WorkflowID{uuidv4Value: id}, err
}

func NewWorkflowID() WorkflowID {
	return WorkflowID{uuidv4Value: newUUIDv4Value()}
}

func (id *WorkflowID) UnmarshalJSON(data []byte) error {
	return id.unmarshalCanonicalJSON(data, "workflow_id")
}

func (id WorkflowID) MarshalText() ([]byte, error) {
	return id.marshalCanonicalText("workflow_id")
}

func (id *WorkflowID) UnmarshalText(text []byte) error {
	return id.unmarshalCanonicalText(text, "workflow_id")
}

func (id WorkflowID) Value() (driver.Value, error) {
	return id.blobValue("workflow_id")
}

func (id *WorkflowID) Scan(src any) error {
	if id == nil {
		return fmt.Errorf("workflow_id destination is nil")
	}
	return id.scanBlob(src, "workflow_id")
}
