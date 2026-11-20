package clientui

type RuntimeConnectionLifecycle string

const (
	RuntimeConnectionConnected    RuntimeConnectionLifecycle = "connected"
	RuntimeConnectionDisconnected RuntimeConnectionLifecycle = "disconnected"
)

func NewRuntimeConnectionLifecycle(disconnected bool) RuntimeConnectionLifecycle {
	if disconnected {
		return RuntimeConnectionDisconnected
	}
	return RuntimeConnectionConnected
}

func (s RuntimeConnectionLifecycle) IsDisconnected() bool {
	return s == RuntimeConnectionDisconnected
}
