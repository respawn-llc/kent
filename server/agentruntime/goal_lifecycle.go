package runtime

type goalLoopLifecycleState uint8

const (
	goalLoopLifecycleIdle goalLoopLifecycleState = iota
	goalLoopLifecycleRunning
	goalLoopLifecycleStopping
)

func (s goalLoopLifecycleState) IsRunning() bool {
	return s != goalLoopLifecycleIdle
}

type goalLaunchTiming uint8

const (
	goalLaunchAfterPublication goalLaunchTiming = iota
	goalLaunchReady
)

type goalLaunch struct {
	timing                   goalLaunchTiming
	firstTurnAlreadyPrompted bool
}
