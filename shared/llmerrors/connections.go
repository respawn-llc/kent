package llmerrors

import (
	"fmt"
	"strings"
	"time"

	"core/shared/config"
)

type ConnectionRemovedError struct{ ID config.ConnectionID }

func (e *ConnectionRemovedError) Error() string {
	return fmt.Sprintf("provider connection %q is no longer defined", e.ID)
}

type UnavailableConnection struct {
	ID          config.ConnectionID
	AvailableAt *time.Time
}

type ConnectionsUnavailableError struct {
	Members []UnavailableConnection
	Causes  []error
}

const ConnectionsUnavailableRecoveryAction = "Retry after cooldown or update the configured connections."

func (e *ConnectionsUnavailableError) Error() string {
	var message strings.Builder
	message.WriteString("Configured connections are unavailable:")
	for _, member := range e.Members {
		fmt.Fprintf(&message, " %s", member.ID)
		if member.AvailableAt != nil {
			fmt.Fprintf(&message, " (available after %s)", member.AvailableAt.UTC().Format(time.RFC3339))
		} else {
			message.WriteString(" (already attempted)")
		}
	}
	message.WriteString(". " + ConnectionsUnavailableRecoveryAction)
	for _, cause := range e.Causes {
		fmt.Fprintf(&message, "\n%v", cause)
	}
	return message.String()
}

func (e *ConnectionsUnavailableError) Unwrap() []error { return e.Causes }
