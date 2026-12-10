package nat

import "time"

// What a client needs to know about the punch's own timing to decide how
// long a punch that has not answered yet is still worth waiting for, before
// a relay is set up alongside it (internal/dial, relaywait.go). Each is
// measured from the start of the client's punch, which is when the
// introduction reached it, and comes on top of the round trips the paths
// themselves take.

// PrimeTime is how late the host's priming may open its NAT: the last rung
// of primeLadder. A host behind a cone NAT holds its normal probes back and
// raises the TTL of its priming probes step by step (see "Who sends
// first"); until a rung reaches its NAT, the client's probes are dropped
// there. A NAT one or two hops away opens at once, one far into the
// provider's network only at the last rung.
func PrimeTime() time.Duration { return primeLadder[len(primeLadder)-1].after }

// PrimeRungTime is when rung n of the priming ladder starts (the last one
// for an n past it).
func PrimeRungTime(n int) time.Duration { return primeLadder[min(n, len(primeLadder)-1)].after }

// PredictPassTime is how long one paced pass over the predicted ports
// takes (see predict.go).
func PredictPassTime() time.Duration { return maxPredicted * predictPace }

// HostSprayLead is how long a host that sprays waits before it starts (see
// hard.go).
func HostSprayLead() time.Duration { return sprayLead }

// SprayTime is how long a whole spray of maxSpray ports takes.
func SprayTime() time.Duration { return maxSpray / sprayBatch * sprayTick }

// SprayHitTime is how long the spray needs for the chance that it has not
// met any of a full set of spares yet to drop below about 2 %: 1,000
// probes (see "Hard-NAT punching" in hard.go).
func SprayHitTime() time.Duration { return 1000 / sprayBatch * sprayTick }

// JointPassTime is how long a client takes to open its spares for a punch
// between two predictable symmetric NATs, one every predictPace (see
// joint.go): by then the one that meets the host's window has probed it.
func JointPassTime() time.Duration { return jointSpares * predictPace }
