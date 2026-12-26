# quic-go, with one change

This is a copy of the packages of [quic-go](https://github.com/quic-go/quic-go) that RemoHop needs, at the version in
[go.mod](../../go.mod), under quic-go's own license (MIT, [LICENSE](LICENSE)). RemoHop imports it in place of the original.

## The change

quic-go sends with NewReno. To NewReno every lost packet is congestion: it sends 30 % less, and from there one packet
more per round trip. A line to another continent, or over a radio link, loses a packet now and then whatever is sent.
At a round trip of 300 ms and one packet in a hundred lost, NewReno gets 0.6 Mbit/s out of a line that has 40, and a
remote desktop shows 5 to 10 frames a second.

[loss_gate.go](internal/congestion/loss_gate.go) stands between the lost packets and the sender. It cuts back once, as
NewReno does, and looks: when as many packets are lost as before, the losses are the line's own, the cutback is taken
back and the line may lose that share from then on. While packets wait in a queue, or when more than a tenth of them
are lost, a loss is congestion at once. With no queue in sight the window grows as CUBIC's does (RFC 9438). The file
explains the rest. [remohop.patch](remohop.patch) is all that differs in quic-go's own files: the calls to the gate in
`internal/congestion/reno_sender.go`.

`REMOHOP_QUIC_LOSS_GATE=0` in the environment of a RemoHop program switches the gate off, for that program only (what
it sends; the other side has a switch of its own).

## Why a copy

quic-go's congestion control cannot be exchanged from outside. A `replace` line in go.mod would do for this module, but
Go ignores it in every module that uses RemoHop as a library: the mobile apps' (`mobile/`) would go on with the
original, and nothing would say so.

## Updating

1. `go get github.com/quic-go/quic-go@vX.Y.Z` here and `go mod tidy`. The original stays in go.mod for the tests.
2. `scripts/quic-go.sh update` makes the copy again. If the patch no longer fits, make the change by hand in a checkout
   of quic-go and write its diff to `remohop.patch`.
3. `scripts/quic-go.sh test` runs quic-go's own tests with the change applied, and `go test ./internal/quic-go/...`
   ours.

CI checks that the copy is what the script makes, and that the version has no known vulnerability (`scripts/quic-go.sh
check` and `vuln`). Nothing here is edited by hand but this file, `remohop.patch`, `remohop_test.go`,
`internal/congestion/loss_gate.go` and its test.
