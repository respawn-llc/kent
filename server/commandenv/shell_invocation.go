package commandenv

import "path/filepath"

// ShellInvocation contains the arguments and argv[0] for one shell command.
type ShellInvocation struct {
	Arguments []string
	Argv0     string
}

// BuildShellInvocation applies the configured shell family's login and startup rules.
func BuildShellInvocation(shellPath, script string, login, suppressUserStartup bool) ShellInvocation {
	name := filepath.Base(shellPath)
	if login {
		switch name {
		case "fish":
			return ShellInvocation{Arguments: []string{"--login", "-c", script}, Argv0: name}
		case "csh", "tcsh":
			return ShellInvocation{Arguments: []string{"-c", script}, Argv0: "-" + name}
		case "sh":
			return ShellInvocation{Arguments: []string{"-c", script}, Argv0: "-sh"}
		default:
			return ShellInvocation{Arguments: []string{"-l", "-c", script}, Argv0: "-" + name}
		}
	}
	if suppressUserStartup {
		switch name {
		case "bash":
			return ShellInvocation{Arguments: []string{"--noprofile", "--norc", "-c", script}, Argv0: name}
		case "zsh":
			return ShellInvocation{Arguments: []string{"-f", "-c", script}, Argv0: name}
		case "fish":
			return ShellInvocation{Arguments: []string{"--no-config", "-c", script}, Argv0: name}
		case "csh", "tcsh":
			return ShellInvocation{Arguments: []string{"-f", "-c", script}, Argv0: name}
		}
	}
	return ShellInvocation{Arguments: []string{"-c", script}, Argv0: name}
}
