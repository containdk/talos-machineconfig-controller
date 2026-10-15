package rollout

// Decide returns the next status and actions. See the package documentation.
func Decide(in Input) Decision {
	return Decision{Status: in.Status}
}
