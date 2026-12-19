package llmerrors

import (
	"fmt"

	"core/shared/config"
)

type APIKeyEnvironment struct {
	Variable string  `json:"environment_variable"`
	EnvFile  *string `json:"env_file,omitempty"`
}

type MissingAPIKeyError struct {
	ConnectionID config.ConnectionID
	Protocol     config.ConnectionProtocol
	Environment  APIKeyEnvironment
}

func (e *MissingAPIKeyError) Error() string {
	if e.Environment.EnvFile == nil {
		return fmt.Sprintf("connection %s requires server environment variable %s; set it in the server launch environment, then restart the server", e.ConnectionID, e.Environment.Variable)
	}
	return fmt.Sprintf("connection %s requires server environment variable %s; set it in %s or the server launch environment, then restart the server", e.ConnectionID, e.Environment.Variable, *e.Environment.EnvFile)
}
