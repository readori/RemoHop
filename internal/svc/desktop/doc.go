// Package desktop is the RemoHop remote desktop. The host captures the screen
// and encodes it with an ffmpeg subprocess, AV1, HEVC or H.264 (GPU encoders
// when present, SVT-AV1, libx264, libx265 or libaom otherwise; 10-bit where
// the encoder and the viewer can), streams it over the P2P
// session, and injects the client's mouse and keyboard input (XTEST on X11,
// SendInput on Windows), relative movement included for a viewer that
// locks the mouse. A client that draws the mouse pointer itself gets it
// apart from the video, as a shape and a position (cursor.go), so that it
// moves at the local mouse's rate. A host without ffmpeg (the RemoHop phone apps)
// serves a provided screen instead (provided.go): native code encodes
// H.264 and injects input, and this package speaks the same protocol. The
// client side is a Go API (Open, Session, Probe,
// Recorder) and the `remohop <ID> desktop` command, which serves a WebCodecs
// browser viewer on loopback and can record the stream to MP4.
package desktop
