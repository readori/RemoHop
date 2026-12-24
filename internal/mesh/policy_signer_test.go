package mesh

import (
	"net/netip"
	"testing"

	"github.com/readori/RemoHop/internal/account/ledger"
	"github.com/readori/RemoHop/internal/auth"
)

// TestPolicyStaysWhenSignerLeaves: a policy this device has adopted stays
// in force when the device that signed it is removed from the account.
// It used to be dropped at the next rebuild of the view: every device
// went back to the open default, and took an older policy from a peer
// (audit, 2026-12).
func TestPolicyStaysWhenSignerLeaves(t *testing.T) {
	ids := []*auth.Identity{newID(t), newID(t), newID(t)}
	st := testAccount(t, ids, []string{"nas", "laptop", "tablet"})
	sign := func(by *auth.Identity, p *Policy) *SignedPolicy {
		t.Helper()
		sp, err := SignPolicy(by, st.AccountID, p)
		if err != nil {
			t.Fatal(err)
		}
		return sp
	}
	rules := []Rule{
		{From: []string{"laptop"}, To: []string{"nas"}},
		{From: []string{"tablet"}, To: []string{"nas"}, Ports: []string{"631/tcp"}},
	}
	sp := sign(ids[1], &Policy{Version: 7, Rules: rules})
	v, err := buildView(ids[0].Public(), st, nil, sp)
	if err != nil {
		t.Fatal(err)
	}
	n := &Node{id: ids[0], flows: newFlows(), learned: map[netip.Prefix]string{}, links: map[string]*link{}}
	n.view.Store(v)
	tablet := &link{key: string(ids[2].Public())}
	ssh := func(vw *view) packet { // the tablet to port 22 of the NAS, which the policy does not allow
		k, _ := parsePacket(ipv4(vw.byKey[tablet.key].Addr4.String(), vw.self.Addr4.String(), protoTCP, tcpSegment(40000, 22, true, 100)))
		return k
	}
	if v.version != 7 || v.signerLeft() || n.admit(tablet, ssh(v)) {
		t.Fatalf("the policy does not apply to begin with: version %d", v.version)
	}

	// The laptop, which signed the policy, is removed from the account.
	ls, err := st.Ledger()
	if err != nil {
		t.Fatal(err)
	}
	e, err := ls.Next(ids[0], ledger.OpRemove, ids[1].Public(), "")
	if err != nil {
		t.Fatal(err)
	}
	st.Log = append(st.Log, e)
	nv, err := buildView(ids[0].Public(), st, nil, v.signed) // as Node.refresh does, and a start from the stored policy
	if err != nil {
		t.Fatal(err)
	}
	n.view.Store(nv)
	if nv.version != 7 || nv.rules.open || n.admit(tablet, ssh(nv)) {
		t.Fatalf("after its signer left: policy version %d, open %v, tablet to nas:22 admitted %v", nv.version, nv.rules.open, n.admit(tablet, ssh(nv)))
	}
	if !nv.signerLeft() {
		t.Error("the view does not say that the policy's signer has left")
	}

	// An older policy a peer still has does not come back, and one the
	// device that left signs now is not taken, whatever its version.
	older := sign(ids[2], &Policy{Version: 3})
	if p, err := nv.verifyPolicy(older); err != nil || newer(older, p.Version, nv.signed, nv.version) {
		t.Errorf("an older policy of a member would replace the one in force (%v)", err)
	}
	if _, err := nv.verifyPolicy(sign(ids[1], &Policy{Version: 99})); err == nil {
		t.Error("a policy signed after its signer left the account was accepted")
	}
	// A view that never had the policy does not take it from that signer.
	fresh, err := buildView(ids[2].Public(), st, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.verifyPolicy(sp); err == nil {
		t.Error("a device that never had the policy accepted it from a signer that has left")
	}
	// A member sets a newer one: that replaces it, as ever.
	next := sign(ids[0], &Policy{Version: 8, Rules: rules})
	p, err := nv.verifyPolicy(next)
	if err != nil || !newer(next, p.Version, nv.signed, nv.version) {
		t.Fatalf("a newer policy of a member does not replace the one in force: %v", err)
	}
	nv2 := *nv
	nv2.setPolicy(next, false)
	if nv2.version != 8 || nv2.signerLeft() {
		t.Errorf("after a member set it again: version %d, signer left %v", nv2.version, nv2.signerLeft())
	}

	// What is not the account's own, or does not bear its signature, is
	// never kept.
	bad := *sp
	bad.Sig = append([]byte(nil), sp.Sig...)
	bad.Sig[0] ^= 1
	if w, err := buildView(ids[0].Public(), st, nil, &bad); err != nil || w.version != 0 || !w.rules.open {
		t.Errorf("a stored policy with a bad signature was kept: %v", err)
	}
}
