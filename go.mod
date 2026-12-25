module github.com/readori/RemoHop

go 1.26.12

require (
	// The PAKE behind password logins. An unreleased module (the last commit is
	// from January 2021) whose README calls it experimental and not
	// standardized; pinned here on purpose. Review any change to this line, and
	// see packaging/README.md ("Not done yet") for the plan to vendor it with a
	// recorded review or move to an implementation of the current CPace draft.
	filippo.io/cpace v0.0.0-20210101143347-24d601e2e469
	github.com/creack/pty v1.1.24
	github.com/ebitengine/purego v0.11.3
	github.com/hanwen/go-fuse/v2 v2.12.1
	github.com/jezek/xgb v1.3.1
	// Reed-Solomon parity for the remote desktop's real-time video
	// (internal/svc/desktop/fec.go): MIT licensed, as is its one
	// dependency, klauspost/cpuid; SIMD on amd64 and arm64, plain Go
	// elsewhere, no cgo. About 0.9 MB of the linux/amd64 binary, most of
	// it the SIMD code.
	github.com/klauspost/reedsolomon v1.15.0
	github.com/modelcontextprotocol/go-sdk v1.9.1
	github.com/quic-go/quic-go v0.67.0
	golang.org/x/net v0.65.0
	golang.org/x/sys v0.51.0
	golang.org/x/term v0.49.0
)

require (
	github.com/godbus/dbus/v5 v5.2.4
	github.com/jchv/go-webview2 v0.0.0-20260205173254-56598839c808
	golang.org/x/crypto v0.62.0
	// QR codes for the two-step check's setup (internal/qrcode): BSD
	// 3-clause, pure Go, no dependencies outside the standard library.
	rsc.io/qr v0.2.0
)

require (
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/gtank/ristretto255 v0.1.2 // indirect
	github.com/jchv/go-winloader v0.0.0-20250406163304-c1995be93bd1 // indirect
	github.com/klauspost/cpuid/v2 v2.4.2 // indirect
	github.com/segmentio/asm v1.1.3 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/oauth2 v0.35.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/time v0.15.0 // indirect
)
