package sqlitegen

import (
	"context"
	"core/internal/testharness/idfixture"
	"core/shared/runtimeids"

	"reflect"
	"testing"
)

func TestListTaskAssignedLabelsByTasksUsesBoundedTaskAssignmentIndex(t *testing.T) {
	db := openSQLiteFixture(t)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`
CREATE TABLE project_labels (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	ordinal INTEGER NOT NULL
);
CREATE TABLE task_label_assignments (
	task_id BLOB NOT NULL,
	label_id TEXT NOT NULL,
	PRIMARY KEY (task_id, label_id)
);`); err != nil {
		t.Fatalf("create query-plan fixture: %v", err)
	}

	requireQueryUsesIndex(
		t,
		db,
		listTaskAssignedLabelsByTasks,
		"sqlite_autoindex_task_label_assignments_1",
		"task-selected",
	)
	requireQueryUsesIndex(
		t,
		db,
		listTaskAssignedLabelsByTasks,
		"sqlite_autoindex_project_labels_1",
		"task-selected",
	)

	if _, err := db.Exec(`
INSERT INTO project_labels (id, name, ordinal) VALUES
	('label-zulu', 'Zulu', 1),
	('label-alpha', 'alpha', 2),
	('label-unrelated', 'Unrelated', 1);
INSERT INTO task_label_assignments (task_id, label_id) VALUES
	(X'435d887d74b943c5a595fda410bbbd35', 'label-zulu'),
	(X'435d887d74b943c5a595fda410bbbd35', 'label-alpha'),
	(X'b947df0bba01432898c5b576a6db8a10', 'label-unrelated');`); err != nil {
		t.Fatalf("seed query-plan fixture: %v", err)
	}
	rows, err := New(db).ListTaskAssignedLabelsByTasks(
		context.Background(),
		[]runtimeids.TaskID{idfixture.TaskID("task-selected"), idfixture.TaskID("task-selected-empty")},
	)
	if err != nil {
		t.Fatalf("ListTaskAssignedLabelsByTasks: %v", err)
	}
	want := []ListTaskAssignedLabelsByTasksRow{
		{TaskID: idfixture.TaskID("task-selected"), LabelID: "label-zulu", LabelName: "Zulu"},
		{TaskID: idfixture.TaskID("task-selected"), LabelID: "label-alpha", LabelName: "alpha"},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("selected task label rows = %+v, want %+v", rows, want)
	}
}
