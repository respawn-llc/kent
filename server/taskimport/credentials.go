package taskimport

import (
	"context"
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
	var values commandenv.Environment
	if serviceEnvironment != nil {
		selected, err := serviceEnvironment.ChildEnvironment(persistenceRoot, false)
		if err != nil {
			return nil, err
		}
		values = selected
	} else {
		var err error
		values, err = commandenv.NewEnvironment(os.Environ())
		if err != nil {
			return nil, err
		}
	}
	commandEnvironment := commandenv.CommandEnvironment{
		Values: &values, ResolveExecutable: serviceEnvironment != nil,
	}
	return githubcredentials.LoginToken(ctx, func(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
		return commandenv.CommandContext(ctx, commandEnvironment, name, args...)
	})
}
