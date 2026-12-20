package taskimport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"

	"core/server/commandenv"
	"core/shared/githubcredentials"
	taskimportpb "core/shared/protoapi/gen/kent/api/task_import"
)

func selectCredential(cliEnv, serverEnv, cliLogin, serverLogin *string) *string {
	for _, token := range []*string{cliEnv, serverEnv, cliLogin, serverLogin} {
		if token != nil {
			return token
		}
	}
	return nil
}

func acquireCredential(
	ctx context.Context,
	cli *taskimportpb.CredentialCandidates,
	lookup func(string) (string, bool),
	serviceEnvironment *commandenv.ServiceEnvironment,
	persistenceRoot string,
) (*string, []string) {
	var warnings []string
	if cli == nil {
		cli = &taskimportpb.CredentialCandidates{}
	}
	if cli.LoginDiagnostic != nil {
		warnings = append(warnings, *cli.LoginDiagnostic)
	}
	token := selectCredential(cli.EnvironmentToken, githubcredentials.EnvironmentToken(lookup), cli.LoginToken, nil)
	if token != nil {
		return token, warnings
	}
	token, err := loginToken(ctx, serviceEnvironment, persistenceRoot)
	if err != nil {
		warnings = append(warnings, err.Error())
	}
	return token, warnings
}

func loginToken(
	ctx context.Context,
	serviceEnvironment *commandenv.ServiceEnvironment,
	persistenceRoot string,
) (*string, error) {
	environment := os.Environ()
	if serviceEnvironment != nil {
		childEnvironment, err := serviceEnvironment.ChildEnvironment(persistenceRoot, false)
		if err != nil {
			return nil, err
		}
		environment = childEnvironment.Entries()
	}
	command, err := commandenv.CommandContext(ctx, serviceEnvironment, "gh", environment, "auth", "token", "--hostname", "github.com")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("GitHub login discovery: %w", err)
	}
	return githubcredentials.LoginTokenFromCommand(command)
}
