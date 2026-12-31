package runtimeids

import (
	"database/sql/driver"
	"fmt"
)

// TaskID is the canonical UUIDv4 identity of a Task.
type TaskID struct {
	uuidv4Value
}

func TaskIDFromProto(raw string) (TaskID, error) {
	return ParseTaskID(raw)
}

// ParseTaskID accepts only the exact lower-case canonical UUIDv4 text form.
func ParseTaskID(raw string) (TaskID, error) {
	id, err := parseCanonicalUUIDv4Value(raw, "task_id")
	return TaskID{uuidv4Value: id}, err
}

func NewTaskID() TaskID {
	return TaskID{uuidv4Value: newUUIDv4Value()}
}

func (id *TaskID) UnmarshalJSON(data []byte) error {
	return id.unmarshalCanonicalJSON(data, "task_id")
}

func (id TaskID) MarshalText() ([]byte, error) {
	return id.marshalCanonicalText("task_id")
}

func (id *TaskID) UnmarshalText(text []byte) error {
	return id.unmarshalCanonicalText(text, "task_id")
}

func (id TaskID) Value() (driver.Value, error) {
	return id.blobValue("task_id")
}

func (id *TaskID) Scan(src any) error {
	if id == nil {
		return fmt.Errorf("task_id destination is nil")
	}
	return id.scanBlob(src, "task_id")
}
