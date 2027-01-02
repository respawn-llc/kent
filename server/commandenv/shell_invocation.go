package commandenv

import (
	"path/filepath"
	"strings"
)

// ShellInvocation contains the arguments and argv[0] for one shell command.
type ShellInvocation struct {
	Arguments []string
	Argv0     string
}

type ShellFamily uint8

const (
	ShellFamilyOther ShellFamily = iota
	ShellFamilyBash
	ShellFamilyZsh
	ShellFamilyFish
	ShellFamilyCsh
	ShellFamilyTcsh
	ShellFamilySh
)

func ConfiguredShellFamily(shellPath string) ShellFamily {
	name := filepath.Base(shellPath)
	if family := shellFamilyForName(name); family != ShellFamilyOther {
		return family
	}
	if !strings.ContainsRune(shellPath, filepath.Separator) {
		return ShellFamilyOther
	}
	target, err := filepath.EvalSymlinks(shellPath)
	if err != nil {
		return ShellFamilyOther
	}
	return shellFamilyForName(filepath.Base(target))
}

func shellFamilyForName(name string) ShellFamily {
	switch name {
	case "bash":
		return ShellFamilyBash
	case "zsh":
		return ShellFamilyZsh
	case "fish":
		return ShellFamilyFish
	case "csh":
		return ShellFamilyCsh
	case "tcsh":
		return ShellFamilyTcsh
	case "sh":
		return ShellFamilySh
	default:
		if isVersionedBashName(name) {
			return ShellFamilyBash
		}
		return ShellFamilyOther
	}
}

func isVersionedBashName(name string) bool {
	version, ok := strings.CutPrefix(name, "bash-")
	if !ok || version == "" {
		return false
	}
	for _, part := range strings.Split(version, ".") {
		if part == "" {
			return false
		}
		for _, digit := range part {
			if digit < '0' || digit > '9' {
				return false
			}
		}
	}
	return true
}

// BuildShellInvocation applies the configured shell family's login and startup rules.
func BuildShellInvocation(shellPath, script string, login, suppressUserStartup bool) ShellInvocation {
	name := filepath.Base(shellPath)
	family := ConfiguredShellFamily(shellPath)
	if login {
		switch family {
		case ShellFamilyFish:
			return ShellInvocation{Arguments: []string{"--login", "-c", script}, Argv0: name}
		case ShellFamilyCsh, ShellFamilyTcsh:
			return ShellInvocation{Arguments: []string{"-c", script}, Argv0: "-" + name}
		case ShellFamilySh:
			return ShellInvocation{Arguments: []string{"-c", script}, Argv0: "-sh"}
		default:
			return ShellInvocation{Arguments: []string{"-l", "-c", script}, Argv0: "-" + name}
		}
	}
	if suppressUserStartup {
		switch family {
		case ShellFamilyZsh:
			return ShellInvocation{Arguments: []string{"-f", "-c", script}, Argv0: name}
		case ShellFamilyFish:
			return ShellInvocation{Arguments: []string{"--no-config", "-c", script}, Argv0: name}
		case ShellFamilyCsh, ShellFamilyTcsh:
			return ShellInvocation{Arguments: []string{"-f", "-c", script}, Argv0: name}
		}
	}
	return ShellInvocation{Arguments: []string{"-c", script}, Argv0: name}
}
