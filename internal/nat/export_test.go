package nat

// Bounds of the predicted-port sweep, for the external tests.
const (
	MaxPredicted  = maxPredicted
	PredictSweeps = predictSweeps
)

// Bounds of hard-NAT punching, for the external tests.
const (
	MaxSpares = maxSpares
	MaxSpray  = maxSpray
)

// SpareCount is the number of spare sockets the session has open.
func SpareCount(s *Session) int { return s.spareCount() }

// LiveSpares is the number of spares open in the process.
func LiveSpares() int {
	spareBudget.mu.Lock()
	defer spareBudget.mu.Unlock()
	return spareBudget.live
}

// MaxHostHard bounds a host's hard-NAT punches at once.
const MaxHostHard = maxHostHard

// Bounds of joint prediction, for the external tests.
const (
	JointSpares      = jointSpares
	JointClientSlack = jointClientSlack
	JointHostSlack   = jointHostSlack
)
