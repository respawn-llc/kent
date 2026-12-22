package commandenv

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"

	"core/shared/config"
)

type Environment struct {
	values map[string]string
}

type commandEnvironmentKind uint8

const (
	nativeCommandEnvironment commandEnvironmentKind = iota + 1
	managedCommandEnvironment
)

// CommandEnvironment is a native ordered export list or a managed environment with PATH lookup.
type CommandEnvironment struct {
	kind    commandEnvironmentKind
	native  []string
	managed Environment
}

func NativeCommandEnvironment(entries []string) CommandEnvironment {
	return CommandEnvironment{kind: nativeCommandEnvironment, native: slices.Clone(entries)}
}

func ManagedCommandEnvironment(environment Environment) CommandEnvironment {
	return CommandEnvironment{kind: managedCommandEnvironment, managed: environment}
}

func (e CommandEnvironment) WithEntries(entries []string) (CommandEnvironment, error) {
	switch e.kind {
	case nativeCommandEnvironment:
		return NativeCommandEnvironment(entries), nil
	case managedCommandEnvironment:
		environment, err := NewEnvironment(entries)
		if err != nil {
			return CommandEnvironment{}, err
		}
		return ManagedCommandEnvironment(environment), nil
	default:
		return CommandEnvironment{}, errors.New("command environment mode is required")
	}
}

func (e CommandEnvironment) Entries() ([]string, error) {
	switch e.kind {
	case nativeCommandEnvironment:
		return slices.Clone(e.native), nil
	case managedCommandEnvironment:
		return e.managed.Entries(), nil
	default:
		return nil, errors.New("command environment mode is required")
	}
}

func (e CommandEnvironment) ManagedEnvironment() (Environment, bool) {
	if e.kind != managedCommandEnvironment {
		return Environment{}, false
	}
	return e.managed, true
}

func (e CommandEnvironment) WithManagedEnvironment(environment Environment) (CommandEnvironment, error) {
	if e.kind != managedCommandEnvironment {
		return CommandEnvironment{}, errors.New("managed command environment is required")
	}
	return ManagedCommandEnvironment(environment), nil
}

func NewEnvironment(entries []string) (Environment, error) {
	return parseEnvironmentEntries(entries)
}

func (e Environment) Lookup(key string) (string, bool) {
	value, ok := e.values[key]
	return value, ok
}

func (e Environment) With(key, value string) Environment {
	values := make(map[string]string, len(e.values)+1)
	for existingKey, existingValue := range e.values {
		values[existingKey] = existingValue
	}
	values[key] = value
	return Environment{values: values}
}

func (e Environment) Without(key string) Environment {
	values := make(map[string]string, len(e.values))
	for existingKey, existingValue := range e.values {
		if existingKey != key {
			values[existingKey] = existingValue
		}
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

func (e ServiceEnvironment) Startup() Environment {
	return e.startup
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
	child := base.With(config.PersistenceRootEnvName, root)
	for _, key := range []string{
		config.ServerHostEnvName,
		config.ServerPortEnvName,
	} {
		if value, present := e.resolver.LaunchEnvironment().Lookup(key); present {
			child = child.With(key, value)
		} else {
			child = child.Without(key)
		}
	}
	child = child.Without(config.SessionIDEnv).Without(config.SessionStepIDEnv)
	if preserveLaunchCI {
		if value, present := e.resolver.LaunchEnvironment().Lookup("CI"); present {
			child = child.With("CI", value)
		} else {
			child = child.Without("CI")
		}
	}
	return child, nil
}
