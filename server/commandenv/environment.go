package commandenv

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"

	"core/shared/config"
)

type Environment struct {
	values map[string]string
}

// CommandEnvironment is the final ordered export list passed to a command.
// Managed enables executable lookup through that same list's PATH. Its zero
// value inherits the process environment.
type CommandEnvironment struct {
	Exports []string
	Managed bool
}

// NativeCommandEnvironment preserves the supplied export order and nil-versus-empty state.
func NativeCommandEnvironment(entries []string) CommandEnvironment {
	return CommandEnvironment{Exports: slices.Clone(entries)}
}

// ManagedCommandEnvironment serializes a selected managed environment once.
func ManagedCommandEnvironment(environment Environment) CommandEnvironment {
	return CommandEnvironment{Exports: environment.Entries(), Managed: true}
}

func (e *ServiceEnvironment) commandEnvironment(
	nativeEntries []string,
	selectManaged func(*ServiceEnvironment) (Environment, error),
) (CommandEnvironment, error) {
	if e == nil {
		return NativeCommandEnvironment(nativeEntries), nil
	}
	environment, err := selectManaged(e)
	if err != nil {
		return CommandEnvironment{}, err
	}
	return ManagedCommandEnvironment(environment), nil
}

// ChildCommandEnvironment selects the startup snapshot or preserves native inheritance.
func (e *ServiceEnvironment) ChildCommandEnvironment(
	nativeEntries []string,
	persistenceRoot string,
	preserveLaunchCI bool,
) (CommandEnvironment, error) {
	return e.commandEnvironment(nativeEntries, func(service *ServiceEnvironment) (Environment, error) {
		return service.ChildEnvironment(persistenceRoot, preserveLaunchCI)
	})
}

// CommandEnvironmentForCommand selects the active Turn or idle capture for commands.
func (e *ServiceEnvironment) CommandEnvironmentForCommand(
	ctx context.Context,
	nativeEntries []string,
	persistenceRoot string,
	preserveLaunchCI bool,
) (CommandEnvironment, error) {
	return e.commandEnvironment(nativeEntries, func(service *ServiceEnvironment) (Environment, error) {
		return service.EnvironmentForCommand(ctx, persistenceRoot, preserveLaunchCI)
	})
}

func NewEnvironment(entries []string) (Environment, error) {
	return parseEnvironmentEntries(entries)
}

func (e Environment) Lookup(key string) (string, bool) {
	value, ok := e.values[key]
	return value, ok
}

// LookupEntry returns the last matching export, as exec uses the last duplicate
// when constructing a child environment.
func LookupEntry(entries []string, key string) (string, bool) {
	for index := len(entries) - 1; index >= 0; index-- {
		entryKey, value, ok := strings.Cut(entries[index], "=")
		if ok && entryKey == key {
			return value, true
		}
	}
	return "", false
}

func (e Environment) WithValues(overrides map[string]string) Environment {
	values := maps.Clone(e.values)
	if values == nil {
		values = make(map[string]string, len(overrides))
	}
	for key, value := range overrides {
		values[key] = value
	}
	return Environment{values: values}
}

func (e Environment) Entries() []string {
	keys := make([]string, 0, len(e.values))
	for key := range e.values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	entries := make([]string, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, key+"="+e.values[key])
	}
	return entries
}

type ServiceEnvironment struct {
	startup  Environment
	resolver EnvironmentCapturer
}

type EnvironmentCapturer interface {
	Capture(context.Context) (Environment, error)
	LaunchEnvironment() Environment
}

func NewServiceEnvironment(resolver EnvironmentCapturer, startup Environment) (ServiceEnvironment, error) {
	if resolver == nil {
		return ServiceEnvironment{}, errors.New("service environment resolver is required")
	}
	if _, ok := startup.Lookup("PATH"); !ok {
		return ServiceEnvironment{}, errors.New("service startup environment has no PATH")
	}
	return ServiceEnvironment{startup: startup, resolver: resolver}, nil
}

func (e ServiceEnvironment) CaptureChildEnvironment(
	ctx context.Context,
	persistenceRoot string,
	preserveLaunchCI bool,
) (Environment, error) {
	if e.resolver == nil {
		return Environment{}, errors.New("service environment resolver is required")
	}
	captured, err := e.resolver.Capture(ctx)
	if err != nil {
		return Environment{}, err
	}
	return e.childEnvironment(captured, persistenceRoot, preserveLaunchCI)
}

func (e ServiceEnvironment) EnvironmentForCommand(
	ctx context.Context,
	persistenceRoot string,
	preserveLaunchCI bool,
) (Environment, error) {
	if turnEnvironment, activeTurn := TurnEnvironmentFromContext(ctx); activeTurn {
		selected, err := turnEnvironment.Resolve()
		if err != nil {
			return Environment{}, &EnvironmentCaptureError{cause: err}
		}
		return selected, nil
	}
	selected, err := e.CaptureChildEnvironment(ctx, persistenceRoot, preserveLaunchCI)
	if err != nil {
		return Environment{}, &EnvironmentCaptureError{cause: err}
	}
	return selected, nil
}

func (e ServiceEnvironment) ChildEnvironment(persistenceRoot string, preserveLaunchCI bool) (Environment, error) {
	if e.resolver == nil {
		return Environment{}, errors.New("service environment resolver is required")
	}
	return e.childEnvironment(e.startup, persistenceRoot, preserveLaunchCI)
}

func (e ServiceEnvironment) childEnvironment(base Environment, persistenceRoot string, preserveLaunchCI bool) (Environment, error) {
	if strings.TrimSpace(persistenceRoot) == "" {
		return Environment{}, errors.New("server persistence root is required for child commands")
	}
	root, err := config.NormalizePersistenceRoot(persistenceRoot)
	if err != nil {
		return Environment{}, err
	}
	child := maps.Clone(base.values)
	child[config.PersistenceRootEnvName] = root
	for _, key := range []string{
		config.ServerHostEnvName,
		config.ServerPortEnvName,
	} {
		if value, present := e.resolver.LaunchEnvironment().Lookup(key); present {
			child[key] = value
		} else {
			delete(child, key)
		}
	}
	delete(child, config.SessionIDEnv)
	delete(child, config.SessionStepIDEnv)
	if preserveLaunchCI {
		if value, present := e.resolver.LaunchEnvironment().Lookup("CI"); present {
			child["CI"] = value
		} else {
			delete(child, "CI")
		}
	}
	return Environment{values: child}, nil
}
