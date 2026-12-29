package config

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
)

type ConnectionID string
type ConnectionSelection []ConnectionID
type ConnectionProtocol string

func SingleConnection(id ConnectionID) *ConnectionSelection {
	selection := ConnectionSelection{id}
	return &selection
}

func (s *ConnectionSelection) ConcreteID() (*ConnectionID, error) {
	if s == nil {
		return nil, &ConnectionReferenceError{}
	}
	if len(*s) != 1 {
		return nil, fmt.Errorf("connection selection must be resolved to one connection before provider preparation")
	}
	return &(*s)[0], nil
}

func (s *ConnectionSelection) TOMLValue() any {
	if len(*s) == 1 {
		return string((*s)[0])
	}
	values := make([]string, len(*s))
	for index, id := range *s {
		values[index] = string(id)
	}
	return values
}

func (s Settings) ConnectionMembers() ([]ConnectionID, error) {
	if s.Connection == nil {
		var eligible []ConnectionID
		for id, c := range s.Connections {
			if c.Protocol.SupportsGeneration() {
				eligible = append(eligible, id)
			}
		}
		if len(eligible) == 1 {
			return eligible, nil
		}
		return nil, &ConnectionReferenceError{}
	}
	members := make([]ConnectionID, 0, len(*s.Connection))
	if len(*s.Connection) == 1 {
		id := (*s.Connection)[0]
		if c, present := s.Connections[id]; present && c.Protocol.SupportsGeneration() {
			return []ConnectionID{id}, nil
		}
		return nil, &ConnectionReferenceError{Connection: &id}
	}
	for _, id := range s.ConnectionOrder {
		if slices.Contains(*s.Connection, id) && s.Connections[id].Protocol.SupportsGeneration() {
			members = append(members, id)
		}
	}
	if len(members) == 0 {
		return nil, &ConnectionReferenceError{Selection: s.Connection}
	}
	return members, nil
}

type ConnectionReplacement struct {
	Previous ConnectionID
	Current  ConnectionID
}

func (r ConnectionReplacement) Valid() bool {
	return r.Previous != "" && r.Current != "" && r.Previous != r.Current
}

// ConnectionScope retains the configured selector independently of a Session's
// concrete binding. An unavailable role is reported only if replacement is needed.
type ConnectionScope struct {
	Selection       *ConnectionSelection
	UnavailableRole *string
}

const (
	ConnectionSystemOne              ConnectionProtocol = "system_one"
	ConnectionResponses              ConnectionProtocol = "responses"
	ConnectionChatGPT                ConnectionProtocol = "chatgpt-codex"
	ConnectionGrokCLIProxy           ConnectionProtocol = "grok-cli-proxy"
	ConnectionGrokOAuthAPI           ConnectionProtocol = "grok-oauth-api"
	ConnectionGrokAPIKey             ConnectionProtocol = "grok-api-key"
	ConnectionDeepSeekAPIKey         ConnectionProtocol = "deepseek-api-key"
	ConnectionOpenCodeGo             ConnectionProtocol = "opencode-go"
	ConnectionOpenCodeConsole        ConnectionProtocol = "opencode-console"
	DefaultOpenAIResponsesEndpoint                      = "https://api.openai.com/v1"
	DefaultDeepSeekResponsesEndpoint                    = "https://api.deepseek.com"
)

func (p ConnectionProtocol) SupportsGeneration() bool {
	switch p {
	case ConnectionChatGPT, ConnectionGrokCLIProxy, ConnectionGrokOAuthAPI, ConnectionGrokAPIKey, ConnectionDeepSeekAPIKey, ConnectionResponses, ConnectionOpenCodeGo, ConnectionOpenCodeConsole:
		return true
	}
	return false
}

type ProviderConnection struct {
	Protocol            ConnectionProtocol
	Endpoint            *string
	EnvironmentVariable *string
	SpeechToTextModel   *string
	Capabilities        ProviderCapabilitiesOverride
}

func (p ConnectionProtocol) IsSubscription() bool {
	switch p {
	case ConnectionChatGPT, ConnectionGrokCLIProxy, ConnectionGrokOAuthAPI:
		return true
	default:
		return false
	}
}

func (p ConnectionProtocol) SupportsSubscriptionUsage() bool {
	return p.IsSubscription() || p == ConnectionOpenCodeGo
}

func (p ConnectionProtocol) IsOpenCode() bool {
	return p == ConnectionOpenCodeGo || p == ConnectionOpenCodeConsole
}

type ConnectionReferenceError struct {
	Connection *ConnectionID
	Selection  *ConnectionSelection
}

func (e *ConnectionReferenceError) Error() string {
	if e.Selection != nil {
		return fmt.Sprintf("connection selection %v has no defined members; add its connections to global config.toml or select an existing connection", *e.Selection)
	}
	if e.Connection == nil {
		return "Kent has no provider connection selected. Run kent in an interactive terminal to set one up, or choose a connection in the server's global config.toml. See " + DocsURL + "/authentication/"
	}
	return fmt.Sprintf("Kent cannot use connection %q for this operation. Check its definition and protocol in the server's global config.toml. See %s/authentication/", *e.Connection, DocsURL)
}

// SelectedConnection reads an already effective reference; role inheritance and
// persisted Session binding selection happen before this lookup.
func (s Settings) SelectedConnection() (ProviderConnection, error) {
	id, err := s.Connection.ConcreteID()
	if err != nil {
		return ProviderConnection{}, err
	}
	connection, err := s.ConnectionDefinition(*id)
	if err != nil {
		return ProviderConnection{}, err
	}
	if !connection.Protocol.SupportsGeneration() {
		return ProviderConnection{}, &ConnectionReferenceError{Connection: id}
	}
	return connection, nil
}

func (s Settings) ConnectionDefinition(id ConnectionID) (ProviderConnection, error) {
	connection, present := s.Connections[id]
	if !present {
		return ProviderConnection{}, &ConnectionReferenceError{Connection: &id}
	}
	return connection, connection.Validate()
}

func (c ProviderConnection) Validate() error {
	if c.SpeechToTextModel != nil && strings.TrimSpace(*c.SpeechToTextModel) == "" {
		return fmt.Errorf("speech_to_text_model cannot be blank; omit it for the built-in model")
	}
	switch c.Protocol {
	case ConnectionChatGPT, ConnectionGrokCLIProxy, ConnectionGrokOAuthAPI:
		if c.Endpoint != nil || c.EnvironmentVariable != nil {
			return fmt.Errorf("%s connections use subscription sign-in, without an endpoint or environment variable", c.Protocol)
		}
	case ConnectionGrokAPIKey, ConnectionOpenCodeGo, ConnectionOpenCodeConsole:
		protocolName := string(c.Protocol)
		if c.Protocol == ConnectionGrokAPIKey {
			protocolName = "Grok API-key"
		}
		if c.Endpoint != nil {
			return fmt.Errorf("%s connections use the official endpoint", protocolName)
		}
		if c.EnvironmentVariable == nil || strings.TrimSpace(*c.EnvironmentVariable) == "" {
			return fmt.Errorf("%s connections require an environment-variable name", protocolName)
		}
	case ConnectionDeepSeekAPIKey:
		if c.EnvironmentVariable == nil || strings.TrimSpace(*c.EnvironmentVariable) == "" {
			return fmt.Errorf("DeepSeek API-key connections require an environment-variable name")
		}
		if c.Endpoint != nil {
			if _, err := NormalizeDeepSeekBase(*c.Endpoint); err != nil {
				return err
			}
		}
	case ConnectionResponses, ConnectionSystemOne:
		if c.Endpoint == nil {
			return fmt.Errorf("%s connections require an endpoint", c.Protocol)
		}
		if err := ValidateResponsesEndpoint(*c.Endpoint); err != nil {
			return err
		}
		if c.EnvironmentVariable != nil && strings.TrimSpace(*c.EnvironmentVariable) == "" {
			return fmt.Errorf("environment_variable cannot be empty; omit it for auth-less access")
		}
	default:
		return fmt.Errorf("unsupported connection protocol %q", c.Protocol)
	}
	return nil
}

// NormalizeDeepSeekBase returns the non-empty absolute DeepSeek base.
func NormalizeDeepSeekBase(value string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(value), "/")
	if trimmed == "" {
		return "", fmt.Errorf("DeepSeek endpoint cannot be empty; omit it for %s", DefaultDeepSeekResponsesEndpoint)
	}
	if err := ValidateResponsesEndpoint(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

// DeepSeekBase resolves a stored endpoint. An absent endpoint is the official base.
func DeepSeekBase(endpoint *string) (string, error) {
	if endpoint == nil {
		return DefaultDeepSeekResponsesEndpoint, nil
	}
	return NormalizeDeepSeekBase(*endpoint)
}

// PersistDeepSeekEndpoint is the in-memory form of a DeepSeek base. The official base is omitted.
func PersistDeepSeekEndpoint(endpoint *string) (*string, error) {
	if endpoint == nil {
		return nil, nil
	}
	base, err := NormalizeDeepSeekBase(*endpoint)
	if err != nil {
		return nil, err
	}
	if base == DefaultDeepSeekResponsesEndpoint {
		return nil, nil
	}
	return &base, nil
}

func ValidateResponsesEndpoint(value string) error {
	endpoint, err := url.Parse(value)
	if err != nil || endpoint.Host == "" || endpoint.Scheme != "http" && endpoint.Scheme != "https" {
		return fmt.Errorf("connection endpoint must be an absolute HTTP or HTTPS URL")
	}
	return nil
}

func ParseConnectionID(value string) (ConnectionID, error) {
	if value == "" || value[0] < 'a' || value[0] > 'z' {
		return "", fmt.Errorf("connection ID %q must begin with a lowercase ASCII letter", value)
	}
	for _, ch := range value {
		if ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_' {
			continue
		}
		return "", fmt.Errorf("connection ID %q must contain only lowercase ASCII letters, digits, hyphens and underscores", value)
	}
	return ConnectionID(value), nil
}

func newConnectionReference(key string, allowSet bool, apply func(*settingsState, *ConnectionSelection), get func(settingsState) *ConnectionSelection) scalarSetting[*ConnectionSelection] {
	return scalarSetting[*ConnectionSelection]{
		key: key, apply: apply, get: get,
		equal: func(a, b *ConnectionSelection) bool { return a == b || a != nil && b != nil && slices.Equal(*a, *b) },
		decodeFile: func(raw settingsFile, path []string) (*ConnectionSelection, bool, error) {
			return lookupFileConnectionSelection(raw, path, key, allowSet)
		},
		doc: settingDocOptions{omitInTOML: true},
	}
}

func lookupFileConnectionSelection(raw settingsFile, path []string, key string, allowSet bool) (*ConnectionSelection, bool, error) {
	value, present, err := lookupFileValue(raw, path)
	if err != nil || !present {
		return nil, present, err
	}
	var values []any
	switch value := value.(type) {
	case string:
		values = []any{value}
	case []any:
		if !allowSet {
			return nil, false, &SettingsKeyTypeError{Key: key, ExpectedType: "string"}
		}
		values = value
	default:
		return nil, false, &SettingsKeyTypeError{Key: key, ExpectedType: "string or array of strings"}
	}
	if len(values) == 0 {
		return nil, false, fmt.Errorf("%s must contain at least one connection ID", key)
	}
	selection := ConnectionSelection{}
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			return nil, false, &SettingsKeyTypeError{Key: key, ExpectedType: "array of strings"}
		}
		id, err := ParseConnectionID(text)
		if err != nil {
			return nil, false, err
		}
		if !slices.Contains(selection, id) {
			selection = append(selection, id)
		}
	}
	return &selection, true, nil
}

type connectionsSetting struct{}

func (connectionsSetting) registryKey() string                     { return "connections" }
func (connectionsSetting) appliesToSubagentRole() bool             { return false }
func (connectionsSetting) appliesToFileLayer(layer FileLayer) bool { return layer == FileGlobal }
func (connectionsSetting) applyDefault(state *settingsState) {
	state.Settings.Connections = make(map[ConnectionID]ProviderConnection)
}

func (connectionsSetting) registerFileKeys(tree *fileKeyTree) {
	template := newFileKeyTree()
	for _, key := range []string{"protocol", "endpoint", "environment_variable", "speech_to_text_model"} {
		template.allowPath([]string{key})
	}
	for _, key := range providerCapabilityKeys {
		template.allowPath(strings.Split(key, "."))
	}
	tree.allowDynamicChildren([]string{"connections"}, func(string) bool { return true }, template)
}

func (connectionsSetting) applyFile(raw settingsFile, file SourceFile, state *settingsState, sources map[string]Origin) error {
	table, present, err := lookupFileTable(raw, []string{"connections"})
	if err != nil || !present {
		return err
	}
	for name := range table {
		id, err := ParseConnectionID(name)
		if err != nil {
			return err
		}
		definition, _, err := lookupFileTable(table, []string{name})
		if err != nil {
			return err
		}
		protocol, _, err := lookupFileStringAllowEmpty(definition, []string{"protocol"})
		if err != nil {
			return err
		}
		connection := ProviderConnection{Protocol: ConnectionProtocol(protocol)}
		for _, field := range []struct {
			key string
			to  **string
		}{{"endpoint", &connection.Endpoint}, {"environment_variable", &connection.EnvironmentVariable}, {"speech_to_text_model", &connection.SpeechToTextModel}} {
			value, present, err := lookupFileStringAllowEmpty(definition, []string{field.key})
			if err != nil {
				return err
			}
			if present {
				*field.to = &value
			}
		}
		connection.Capabilities, err = readConnectionCapabilities(definition)
		if err != nil {
			return fmt.Errorf("connections.%s: %w", name, err)
		}
		if connection.Protocol == ConnectionDeepSeekAPIKey {
			persisted, err := PersistDeepSeekEndpoint(connection.Endpoint)
			if err != nil {
				return fmt.Errorf("connections.%s: %w", name, err)
			}
			connection.Endpoint = persisted
		}
		if err := connection.Validate(); err != nil {
			return fmt.Errorf("connections.%s: %w", name, err)
		}
		state.Settings.Connections[id] = connection
		key := "connections." + name
		sources[key] = fileOrigin(key, file)
	}
	return nil
}

func readConnectionCapabilities(definition settingsFile) (ProviderCapabilitiesOverride, error) {
	var result ProviderCapabilitiesOverride
	raw, present, err := lookupFileTable(definition, []string{"provider_capabilities"})
	if err != nil || !present {
		return result, err
	}
	result.ProviderID, present, err = lookupFileString(raw, []string{"provider_id"})
	if err != nil {
		return result, err
	}
	if !present {
		return result, errProviderCapabilitiesNeedID
	}
	for _, field := range []struct {
		key string
		to  *bool
	}{
		{"supports_responses_api", &result.SupportsResponsesAPI},
		{"supports_fast_mode", &result.SupportsFastMode},
		{"supports_responses_compact", &result.SupportsResponsesCompact},
		{"supports_prompt_cache_key", &result.SupportsPromptCacheKey},
		{"supports_native_web_search", &result.SupportsNativeWebSearch},
		{"supports_reasoning_encrypted", &result.SupportsReasoningEncrypted},
		{"supports_server_side_context_edit", &result.SupportsServerSideContextEdit},
		{"supports_provider_verbosity", &result.SupportsProviderVerbosity},
		{"is_openai_first_party", &result.IsOpenAIFirstParty},
	} {
		*field.to, _, err = lookupFileBool(raw, []string{field.key})
		if err != nil {
			return result, err
		}
	}
	return result, nil
}
