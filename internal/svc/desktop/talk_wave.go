package desktop

import (
	"context"
	"errors"
	"io"
	"time"
)

// Playing PCM through a device that takes buffers in turn: Windows' waveOut
// (talk_waveout_windows.go), where ffmpeg has no output device. The logic
// lives here, apart from the system calls, so that tests run it on any
// system against a fake device.

// waveDevice plays buffers in the order they are submitted.
type waveDevice interface {
	// submit copies buf (whole sample frames) into slot i and queues it.
	submit(i int, buf []byte) error
	// idle reports whether slot i is free: never submitted, or played.
	idle(i int) bool
}

const (
	// waveSlots buffers of waveSlotDur each: at most 100 ms queued in the
	// device, enough to ride over a late read without adding much delay.
	waveSlots   = 5
	waveSlotDur = 20 * time.Millisecond
	// wavePoll is how often a full device is looked at again.
	wavePoll = 4 * time.Millisecond
)

// waveSlotBytes is the size of one slot of 16-bit PCM at 48 kHz.
func waveSlotBytes(channels int) int {
	return int(waveSlotDur/time.Millisecond) * audioSampleRate / 1000 * 2 * channels
}

// playPCM reads PCM from r in slots of size bytes (frame bytes per sample
// frame) and plays them through d's nslots slots, waiting for a free one
// when all are queued: the device's pace holds the reader back, so what
// is queued stays within nslots slots. At the end of r it waits for the
// device to play what it has. It returns when r ends or ctx is done.
func playPCM(ctx context.Context, r io.Reader, d waveDevice, nslots, size, frame int, poll time.Duration) error {
	buf := make([]byte, size)
	next := 0
	wait := func(i int) error {
		for !d.idle(i) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(poll):
			}
		}
		return nil
	}
	for {
		n, rerr := io.ReadFull(r, buf)
		n -= n % frame
		if n > 0 {
			if err := wait(next); err != nil {
				return err
			}
			if err := d.submit(next, buf[:n]); err != nil {
				return err
			}
			next = (next + 1) % nslots
		}
		if rerr == nil {
			continue
		}
		if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return rerr
		}
		for i := range nslots {
			if err := wait(i); err != nil {
				return err
			}
		}
		return nil
	}
}
