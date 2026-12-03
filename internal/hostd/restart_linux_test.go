package hostd

import "testing"

func TestUnattendedUnit(t *testing.T) {
	yes := func() bool { return true }
	no := func() bool { return false }
	for _, tc := range []struct {
		cgroup string
		linger func() bool
		want   bool
	}{
		{"0::/system.slice/remohop.service\n", no, true},
		{"0::/system.slice/my-host.service\n", no, true},
		{"0::/user.slice/user-1000.slice/user@1000.service/app.slice/remohop.service\n", yes, true},
		{"0::/user.slice/user-1000.slice/user@1000.service/app.slice/remohop.service\n", no, false},
		// The desktop app started by the desktop's autostart.
		{"0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-gnome-remohop-1234@autostart.service\n", yes, false},
		// sudo in a terminal: root, in a login session.
		{"0::/user.slice/user-1000.slice/session-3.scope\n", yes, false},
		{"0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-org.gnome.Terminal.slice/vte-spawn-1.scope\n", yes, false},
		{"", yes, false},
		{"12:pids:/system.slice/remohop.service\n", no, false}, // cgroup v1 only: not known
	} {
		if got := unattendedUnit(tc.cgroup, tc.linger); got != tc.want {
			t.Errorf("%q: %v, want %v", tc.cgroup, got, tc.want)
		}
	}
}
