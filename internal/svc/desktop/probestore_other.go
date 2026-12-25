//go:build !windows && !linux

package desktop

import "runtime"

// graphicsDrivers: on macOS the GPU encoders are the system's
// (VideoToolbox), and change with it; the kept results go by this program
// and the ffmpeg binary, and by storedProbeLife.
func graphicsDrivers() string { return runtime.GOOS }

func probeContext() string { return "" }
