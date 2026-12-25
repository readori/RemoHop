//go:build !windows

package desktop

import "context"

// warmCapture makes the capture's test runs at the host's start. Only
// Windows has any (Desktop Duplication and the GPU chains behind it).
func warmCapture(context.Context, string, []encRequest, []*encoder) {}
