package commandenv

import (
	"errors"
	"sort"
)

type Environment struct {
	values map[string]string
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
	resolver *Resolver
}

func NewServiceEnvironment(resolver *Resolver, startup Environment) (ServiceEnvironment, error) {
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

func (e ServiceEnvironment) Resolver() *Resolver {
	return e.resolver
}
