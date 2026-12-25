package desktop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/config"
)

// The test runs of GPU encoders are as slow as the driver is. On a PC with
// Intel graphics one run of Quick Sync took 6 to 10 s, whether the encoder
// worked or not, and a host made them all again at every start: 18 s
// before the first picture of its first session, and some two minutes of
// them once the host's start made the runs for every kind of viewer
// (warmEncoders), during which a session that came early still waited.
//
// What they find is therefore kept in a file in the configuration
// directory, and a host that starts later uses it without a test run:
//
//   - for the GPU encoders that ffmpeg runs (their plain test and the one
//     at 10 bits), working or not, and for the GPU chain that worked
//     behind Desktop Duplication. The software encoders' runs are quick
//     and say the same every time; they are made as before.
//   - while nothing it depends on has changed: the ffmpeg binary, the
//     arguments of the test run (runOf), the system and its graphics
//     drivers, and whether the runs are made by a service (systemKey). A
//     new ffmpeg or driver tests everything again; a new version of
//     RemoHop only what it tests in another way.
//   - for storedProbeLife at most.
//
// What is kept is corrected where it is found to be wrong, and no session
// waits for that:
//
//   - A failure taken from the file is as old as it is, so it is tried
//     again in the background (refreshProbes) once the host has started,
//     and after every session's start as failures always were: a driver
//     installed meanwhile is found without a restart.
//   - A success that no longer holds (the GPU is gone, its driver broke)
//     is found by the first session that uses it: the encoder produces
//     nothing and the session moves to the next one, as it does where an
//     encoder refuses the session's size. The encoder is then tested
//     again (retestEncoder), and the failure replaces what was kept.
//   - A test run that ran out of time says nothing about the encoder
//     (the PC was busy): it is not kept.
const storedProbeLife = 30 * 24 * time.Hour

// probeStoreFile is where the results are kept; "" keeps nothing. A
// variable for tests, which keep nothing unless they set it.
var probeStoreFile = sync.OnceValue(func() string {
	dir, err := config.Dir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "encoder-tests.json")
})

type storedResult struct {
	OK  bool      `json:"ok"`
	Err string    `json:"err,omitempty"`
	At  time.Time `json:"at"`
	// Run is runOf the test run's arguments.
	Run string `json:"run"`
}

type storedBinary struct {
	Size     int64                   `json:"size"`
	Mtime    time.Time               `json:"mtime"`
	Encoders map[string]storedResult `json:"encoders,omitempty"`
	// Chains: the GPU chain that worked for an encoder behind a Desktop
	// Duplication output ("h264_qsv@0"), with when it was found.
	Chains map[string]storedChain `json:"gpu_chains,omitempty"`
}

type storedChain struct {
	Chain string    `json:"chain"`
	At    time.Time `json:"at"`
	Run   string    `json:"run"`
}

// runOf names a test run by its arguments: a result is kept for exactly
// the run that found it.
func runOf(args []string) string {
	h := sha256.New()
	for _, a := range args {
		fmt.Fprintf(h, "%d:%s\n", len(a), a)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

type storedProbes struct {
	Version int `json:"version"`
	// System is systemKey when the results were found.
	System string                   `json:"system"`
	FFmpeg map[string]*storedBinary `json:"ffmpeg"`
}

var (
	storeMu sync.Mutex
	// store is the file's content, read once per file (storeFrom).
	store     *storedProbes
	storeFrom string
)

// systemKey names what a kept result depends on besides the ffmpeg binary
// and the run's arguments: the system, its graphics drivers, and where
// the runs are made (probeContext). A variable for tests.
var systemKey = func() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s/%s\n%s\n%s\n", runtime.GOOS, runtime.GOARCH, graphicsDrivers(), probeContext())
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// loadStore returns the kept results for this system, reading the file the
// first time. Call it with storeMu held. nil: nothing is kept.
func loadStore() *storedProbes {
	path := probeStoreFile()
	if path == "" {
		return nil
	}
	if store != nil && storeFrom == path {
		return store
	}
	key := systemKey()
	s := &storedProbes{}
	if b, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(b, s) != nil || s.Version != 1 || s.System != key {
			s = &storedProbes{} // another system or driver: all of it is tested again
		}
	}
	s.Version, s.System = 1, key
	if s.FFmpeg == nil {
		s.FFmpeg = map[string]*storedBinary{}
	}
	n := 0
	for _, b := range s.FFmpeg {
		n += len(b.Encoders) + len(b.Chains)
	}
	if n > 0 {
		// Once per start, so that a log shows why it has no test runs of
		// the GPU encoders, and what to do to have them made again.
		slog.Info("desktop: using what earlier test runs of the GPU encoders found; delete the file to have them made again",
			"file", path, "results", n)
	}
	store, storeFrom = s, path
	return s
}

// saveStore writes the kept results. Call it with storeMu held.
func saveStore(s *storedProbes) {
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return
	}
	// Through a file of its own beside it: another RemoHop of the same
	// user (the app and a host started by hand) may write at the same
	// time, and a reader must never see half a file.
	tmp, err := os.CreateTemp(filepath.Dir(storeFrom), filepath.Base(storeFrom)+".*.tmp")
	if err == nil {
		_, err = tmp.Write(b)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), storeFrom)
		}
		if err != nil {
			os.Remove(tmp.Name())
		}
	}
	if err != nil {
		slog.Debug("desktop: the encoders' test results could not be kept", "err", err)
	}
}

// storedBin is what is kept about the ffmpeg binary bin at path ffmpeg, or
// nil: nothing is kept about a binary that cannot be identified, or about
// one that has changed. create: start keeping. Call it with storeMu held.
func storedBin(s *storedProbes, ffmpeg string, bin binStamp, create bool) *storedBinary {
	if s == nil || ffmpeg == "" || !bin.ok {
		return nil
	}
	b := s.FFmpeg[ffmpeg]
	if b != nil && (b.Size != bin.size || !b.Mtime.Equal(bin.mtime)) {
		b = nil
	}
	if b == nil && create {
		b = &storedBinary{Size: bin.size, Mtime: bin.mtime}
		s.FFmpeg[ffmpeg] = b
	}
	return b
}

// keepable says whether e's test runs are worth keeping: those of a GPU
// encoder that ffmpeg runs.
func keepable(e *encoder) bool { return e != nil && e.hw && !e.vt }

// storedProbe is what an earlier host found for e (name: its name, with
// tenBitSuffix for the run at 10 bits) with this ffmpeg binary, if that is
// kept and not too old.
func storedProbe(ffmpeg string, bin binStamp, e *encoder, name string) (probed, bool) {
	if !keepable(e) || ffmpeg == "" || !bin.ok {
		return probed{}, false
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	b := storedBin(loadStore(), ffmpeg, bin, false)
	if b == nil {
		return probed{}, false
	}
	r, ok := b.Encoders[name]
	if !ok || r.Run != runOf(testEncodeArgs(e, strings.HasSuffix(name, tenBitSuffix))) ||
		time.Since(r.At) >= storedProbeLife || r.At.After(time.Now().Add(time.Hour)) {
		return probed{}, false
	}
	p := probed{enc: e, at: r.At, bin: bin}
	if !r.OK {
		p.err = errors.New(r.Err)
		keptFailure.Store(true)
	}
	return p, true
}

// keptFailure is set once a failure was taken from the file: the host's
// start then has it tried again in the background (warmEncoders).
var keptFailure atomic.Bool

// keepProbe keeps what a test run of e found.
func keepProbe(ffmpeg string, bin binStamp, e *encoder, name string, p probed) {
	if !keepable(e) || ffmpeg == "" || !bin.ok {
		return
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	s := loadStore()
	b := storedBin(s, ffmpeg, bin, true)
	if b == nil {
		return
	}
	if errors.Is(p.err, context.DeadlineExceeded) {
		// The run was cut short: that is the PC being busy, not the
		// encoder. What was kept before is not to be trusted either.
		if _, ok := b.Encoders[name]; ok {
			delete(b.Encoders, name)
			saveStore(s)
		}
		return
	}
	if b.Encoders == nil {
		b.Encoders = map[string]storedResult{}
	}
	r := storedResult{OK: p.err == nil, At: p.at, Run: runOf(testEncodeArgs(e, strings.HasSuffix(name, tenBitSuffix)))}
	if p.err != nil {
		r.Err = p.err.Error()
		if len(r.Err) > 300 {
			r.Err = r.Err[:300]
		}
	}
	if old, ok := b.Encoders[name]; ok && old.OK == r.OK && old.Run == r.Run &&
		r.At.Sub(old.At) < 24*time.Hour && !r.At.Before(old.At) {
		// Found again what is kept (a failure tried again, whose text
		// differs by an address at most): writing that once a day is
		// often enough.
		return
	}
	b.Encoders[name] = r
	saveStore(s)
}

// storedGPUChain is the GPU chain an earlier host found to work for the
// encoder name behind Desktop Duplication output idx, with runOf the test
// run that found it, if that is kept and not too old.
func storedGPUChain(ffmpeg string, bin binStamp, name string, idx int) (chain, run string, ok bool) {
	storeMu.Lock()
	defer storeMu.Unlock()
	b := storedBin(loadStore(), ffmpeg, bin, false)
	if b == nil {
		return "", "", false
	}
	c, ok := b.Chains[fmt.Sprintf("%s@%d", name, idx)]
	if !ok || time.Since(c.At) >= storedProbeLife || c.At.After(time.Now().Add(time.Hour)) {
		return "", "", false
	}
	return c.Chain, c.Run, true
}

// keepGPUChain keeps the GPU chain that worked, with runOf its test run.
// One that did not work is not kept: the test runs behind Desktop
// Duplication, which fails while the screen is locked or off, and that is
// no property of the PC.
func keepGPUChain(ffmpeg string, bin binStamp, name string, idx int, chain, run string) {
	storeMu.Lock()
	defer storeMu.Unlock()
	s := loadStore()
	b := storedBin(s, ffmpeg, bin, true)
	if b == nil {
		return
	}
	if b.Chains == nil {
		b.Chains = map[string]storedChain{}
	}
	b.Chains[fmt.Sprintf("%s@%d", name, idx)] = storedChain{Chain: chain, At: time.Now(), Run: run}
	saveStore(s)
}

// forgetStoredGPUChain drops the GPU chain kept for the encoder name
// behind output idx: it failed in a session (forgetGPUChain).
func forgetStoredGPUChain(ffmpeg string, name string, idx int) {
	storeMu.Lock()
	defer storeMu.Unlock()
	s := loadStore()
	if s == nil {
		return
	}
	b := s.FFmpeg[ffmpeg]
	k := fmt.Sprintf("%s@%d", name, idx)
	if b == nil {
		return
	}
	if _, ok := b.Chains[k]; ok {
		delete(b.Chains, k)
		saveStore(s)
	}
}
