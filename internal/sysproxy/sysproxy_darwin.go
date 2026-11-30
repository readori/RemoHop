package sysproxy

import (
	"context"
	"os/exec"
	"time"
)

func init() {
	// scutil prints the proxies of the primary network service, as System
	// Settings shows them.
	readSystem = func() (System, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--proxy").Output()
		if err != nil {
			return System{}, err
		}
		return parseScutil(string(out)), nil
	}
}
