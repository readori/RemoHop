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
