//go:build !darwin

package desktop

import "errors"

// VideoToolbox exists on macOS only (vt_darwin.go, vt_session_darwin.go).

var errNoVT = errors.New("VideoToolbox is a macOS encoder")

func vtListed() bool { return false }

// noFFmpegScreen: only macOS shares the screen without ffmpeg.
func noFFmpegScreen() bool { return false }

func vtTestEncode(hevc, tenBit bool) error { return errNoVT }

func (h *hostSession) startVT(overlap bool) error { return errNoVT }

// vtRun is never made off macOS.
type vtRun struct{ out chan encFrame }

func (r *vtRun) err() error { return errNoVT }

func (r *vtRun) ownFailure() bool { return true }
