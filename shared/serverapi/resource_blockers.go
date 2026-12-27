package serverapi

type ResourceBlockers struct {
	Held, Pending []string
}

func (*ResourceBlockers) Error() string { return "Session has outstanding resource claims" }
