package runtime

import (
	"context"
	"testing"
	"time"

	"core/internal/testharness/postprocessfixture"
	"core/internal/testharness/testsetup"
	shelltool "core/server/tools/shell"
	"core/server/tools/shell/postprocess"
	"core/shared/config"
)

type backgroundShellTestFixture struct {
	manager *shelltool.Manager
}

func newBackgroundShellTestFixture(t testing.TB) *backgroundShellTestFixture {
	t.Helper()
	manager, err := shelltool.NewManager(t.TempDir(), shelltool.WithMinimumExecToBgTime(time.Millisecond))
	if err != nil {
		t.Fatalf("new shell manager: %v", err)
	}
	fixture := &backgroundShellTestFixture{manager: manager}
	t.Cleanup(func() {
		if closeErr := manager.Close(); closeErr != nil {
			t.Errorf("close shell manager: %v", closeErr)
		}
	})
	return fixture
}

func (fixture *backgroundShellTestFixture) start(
	t testing.TB,
	ownerSessionID string,
	workdir string,
	displayCommand string,
	keepStdinOpen bool,
	command ...string,
) shelltool.ExecResult {
	t.Helper()
	result, err := fixture.manager.Start(context.Background(), shelltool.ExecRequest{
		OwnerSessionShortID: testsetup.ShellLogSessionShortID(t),
		Postprocessor:       postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
		Command:             command,
		DisplayCommand:      displayCommand,
		OwnerSessionID:      ownerSessionID,
		Workdir:             workdir,
		YieldTime:           time.Millisecond,
		KeepStdinOpen:       keepStdinOpen,
	})
	if err != nil {
		t.Fatalf("start shell %q: %v", displayCommand, err)
	}
	if !result.Running {
		t.Fatalf("shell %q did not remain running: %+v", displayCommand, result)
	}
	return result
}
