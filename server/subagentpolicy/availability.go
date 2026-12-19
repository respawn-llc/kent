package subagentpolicy

import (
	"core/shared/config"
	"core/shared/serverapi"
)

func Available(settings config.Settings, context config.SubagentInvocationContext) []string {
	names := append([]string{config.DefaultSubagentRole}, config.AvailableSubagentRoleNames(settings, false)...)
	out := make([]string, 0, len(names))
	for _, name := range names {
		lookup := config.LookupSubagentRole(settings, name)
		if roleTargetAllowed(settings, context, lookup) {
			out = append(out, name)
		}
	}
	if len(out) == 1 && out[0] == config.BuiltInSubagentRoleFast {
		return nil
	}
	return out
}

func denial(kind serverapi.SubagentLaunchDenialKind, target *string, availableRoles []string) error {
	return &serverapi.SubagentLaunchDeniedError{Kind: kind, Target: target, AvailableRoles: availableRoles}
}
