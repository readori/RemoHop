package vnet

import "testing"

// Random ports never look like a sequence: a test of a NAT that cannot be
// predicted failed when two of them happened to be neighbours.
func TestRandomPortsKeepApart(t *testing.T) {
	n := New()
	b := n.NAT("203.0.113.10", Symmetric)
	b.SetRandomPorts(true)
	b.SeedPorts(1)
	var last []uint16
	for i := range 20000 {
		b.mu.Lock()
		p := b.allocLocked()
		b.mu.Unlock()
		for _, q := range last {
			if d := int16(p - q); d > -256 && d < 256 {
				t.Fatalf("draw %d: port %d is %d from one of the last eight", i, p, d)
			}
		}
		if last = append(last, p); len(last) > 8 {
			last = last[1:]
		}
	}
}
