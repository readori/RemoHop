// Command hiddongle tests a RemoHop HID dongle from a computer, before any
// iOS app work: it connects to the dongle's control service over Bluetooth
// LE (macOS or Linux) and sends input that the dongle plays to the phone it
// is paired with. See hardware/hid-dongle/README.md.
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/readori/RemoHop/tools/hiddongle/hidkey"
	"github.com/readori/RemoHop/tools/hiddongle/proto"
	"tinygo.org/x/bluetooth"
)

const usage = `usage: hiddongle [flags] command [arguments]

Setup:
  scan                    list RemoHop dongles nearby
  claim                   give the dongle a new key (dongle in pairing mode) and save it
  info                    show the dongle's version, features and state (no key needed)

Input (after the key is claimed):
  type TEXT               type ASCII text (US layout)
  key COMBO...            press combinations: cmd+h, cmd+space, globe+up, shift+tab, esc
  hold COMBO SECONDS      hold a combination down (for long presses)
  button NAME             iOS buttons: home, search, lock, keyboard, playpause,
                          volup, voldown, mute, brightup, brightdown
  move DX DY              move the pointer by raw counts
  moveto X Y              place the pointer at X, Y (fractions 0 to 1);
                          flags -precise and -home go before the command
  home [tl|tr|bl|br]      pin the pointer in a corner
  click [left|right|middle|back|forward]
  tap X Y                 moveto -precise, then a left click
  scroll V [H]            scroll by notches (positive: down, right)
  screen W H              set the screen size in points (and -gain, -step, -interval)
  calibrate               measure the pointer's gain (see the README)
  absolute X Y            the experimental absolute pointer (fractions 0 to 1)
  ping [N]                measure round trips
  release                 release every key and button
  demo                    a short tour: Spotlight, typing, Home

Flags:
`

func main() {
	log.SetFlags(0)
	log.SetPrefix("hiddongle: ")
	addr := flag.String("addr", "", "connect to this address only (as scan prints it)")
	keyFile := flag.String("key", defaultKeyFile(), "file that holds the dongle's key")
	verbose := flag.Bool("v", false, "print every frame")
	withResponse := flag.Bool("acked-writes", false, "use write requests for input too (slower, shows link errors)")
	precise := flag.Bool("precise", false, "moveto: home first if the position may be off")
	homeFirst := flag.Bool("home", false, "moveto: always home first")
	gain := flag.Float64("gain", 1, "screen, calibrate: points per count")
	step := flag.Int("step", 8, "screen, calibrate: counts per report")
	interval := flag.Int("interval", 15, "screen, calibrate: ms between reports")
	counts := flag.Int("counts", 200, "calibrate: counts to move on each axis")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
	}
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		flag.Usage()
		os.Exit(2)
	}

	adapter := bluetooth.DefaultAdapter
	if err := adapter.Enable(); err != nil {
		log.Fatalf("Bluetooth: %v", err)
	}
	cmd, args := args[0], args[1:]
	if cmd == "scan" {
		scan(adapter)
		return
	}

	s, err := connect(adapter, *addr, *verbose)
	if err != nil {
		log.Fatal(err)
	}
	defer s.close()
	s.withResponse = *withResponse

	switch cmd {
	case "info":
		c, _, err := s.challenge()
		check(err)
		fmt.Printf("firmware %d.%d\nfeatures:", c.Major, c.Minor)
		if c.Features&proto.FeatureGlobe != 0 {
			fmt.Print(" globe")
		}
		if c.Features&proto.FeatureAbsolute != 0 {
			fmt.Print(" absolute")
		}
		fmt.Printf("\npairing mode: %v\nkey claimed: %v\n", c.State&proto.StatePairing != 0, c.State&proto.StateClaimed != 0)
		return
	case "claim":
		var key [proto.KeyLen]byte
		rand.Read(key[:])
		check(s.claim(key))
		check(saveKey(*keyFile, key))
		fmt.Printf("claimed; key saved in %s\n", *keyFile)
		check(s.auth(key))
		fmt.Println("authenticated with the new key")
		return
	}

	key, err := loadKey(*keyFile)
	if err != nil {
		log.Fatalf("%v (run claim first)", err)
	}
	check(s.auth(key))

	var recs []proto.Record
	cfg := proto.DefaultPointerConfig
	cfg.GainX = uint16(*gain*1000 + 0.5)
	cfg.GainY = cfg.GainX
	cfg.Step = uint8(*step)
	cfg.IntervalMS = uint8(*interval)

	switch cmd {
	case "type":
		need(args, 1)
		r, err := s.text(strings.Join(args, " "))
		check(err)
		recs = r
	case "key":
		need(args, 1)
		for _, a := range args {
			recs = append(recs, comboRecords(a)...)
		}
	case "hold":
		need(args, 2)
		secs, err := strconv.ParseFloat(args[1], 64)
		check(err)
		recs = comboRecords(args[0])
		// The hold happens on this side: press now, release after the wait.
		check(s.send(recs[:len(recs)/2]...))
		time.Sleep(time.Duration(secs * float64(time.Second)))
		recs = recs[len(recs)/2:]
	case "button":
		need(args, 1)
		u, ok := buttons[args[0]]
		if !ok {
			log.Fatalf("unknown button %q", args[0])
		}
		recs = []proto.Record{proto.Consumer(u, true), proto.Consumer(u, false)}
	case "move":
		need(args, 2)
		recs = []proto.Record{proto.Move(int16(atoi(args[0])), int16(atoi(args[1])))}
	case "moveto", "tap":
		need(args, 2)
		var flags byte
		if *precise || cmd == "tap" {
			flags |= proto.MoveToPrecise
		}
		if *homeFirst {
			flags |= proto.MoveToHome
		}
		recs = []proto.Record{proto.MoveTo(frac(args[0]), frac(args[1]), flags)}
		if cmd == "tap" {
			recs = append(recs, proto.Buttons(proto.ButtonLeft), proto.Buttons(0))
		}
	case "home":
		corner := byte(proto.CornerTopLeft)
		if len(args) > 0 {
			c, ok := map[string]byte{"tl": 0, "tr": 1, "bl": 2, "br": 3}[args[0]]
			if !ok {
				log.Fatalf("corner is tl, tr, bl or br")
			}
			corner = c
		}
		recs = []proto.Record{proto.Home(corner)}
	case "click":
		b := byte(proto.ButtonLeft)
		if len(args) > 0 {
			v, ok := map[string]byte{"left": proto.ButtonLeft, "right": proto.ButtonRight, "middle": proto.ButtonMiddle,
				"back": proto.ButtonBack, "forward": proto.ButtonForward}[args[0]]
			if !ok {
				log.Fatalf("unknown mouse button %q", args[0])
			}
			b = v
		}
		recs = []proto.Record{proto.Buttons(b), proto.Buttons(0)}
	case "scroll":
		need(args, 1)
		h := 0
		if len(args) > 1 {
			h = atoi(args[1])
		}
		recs = []proto.Record{proto.Wheel(int8(atoi(args[0])), int8(h))}
	case "screen":
		need(args, 2)
		cfg.Width, cfg.Height = uint16(atoi(args[0])), uint16(atoi(args[1]))
		recs = []proto.Record{cfg.Record()}
	case "calibrate":
		calibrate(s, cfg, *counts)
		return
	case "absolute":
		need(args, 2)
		recs = []proto.Record{proto.Absolute(frac(args[0]), frac(args[1]), 0)}
	case "ping":
		n := 10
		if len(args) > 0 {
			n = atoi(args[0])
		}
		ping(s, n)
		return
	case "release":
		recs = []proto.Record{proto.ReleaseAll()}
	case "demo":
		demo(s)
		return
	default:
		flag.Usage()
		os.Exit(2)
	}
	check(s.send(recs...))
	check(s.drain(60 * time.Second))
}

var buttons = map[string]uint16{
	"home": hidkey.ConsumerHome, "search": hidkey.ConsumerSearch, "lock": hidkey.ConsumerLockScreen,
	"keyboard": hidkey.ConsumerKeyboardShow, "playpause": hidkey.ConsumerPlayPause,
	"volup": hidkey.ConsumerVolumeUp, "voldown": hidkey.ConsumerVolumeDown, "mute": hidkey.ConsumerMute,
	"brightup": hidkey.ConsumerBrightnessUp, "brightdown": hidkey.ConsumerBrightnessDn,
}

// comboRecords presses a combination and releases it: modifiers first,
// then the key, released in the opposite order. The first half of the
// records presses, the second half releases.
func comboRecords(s string) []proto.Record {
	c, err := hidkey.ParseCombo(s)
	check(err)
	var down, up []proto.Record
	if c.Globe {
		down = append(down, proto.Globe(true))
		up = append([]proto.Record{proto.Globe(false)}, up...)
	}
	for bit := 0; bit < 8; bit++ {
		if c.Mods&(1<<bit) != 0 {
			u := byte(0xE0 + bit)
			down = append(down, proto.Key(u, true))
			up = append([]proto.Record{proto.Key(u, false)}, up...)
		}
	}
	switch c.Key.Page {
	case hidkey.PageKeyboard:
		down = append(down, proto.Key(byte(c.Key.Usage), true))
		up = append([]proto.Record{proto.Key(byte(c.Key.Usage), false)}, up...)
	case hidkey.PageConsumer:
		down = append(down, proto.Consumer(c.Key.Usage, true))
		up = append([]proto.Record{proto.Consumer(c.Key.Usage, false)}, up...)
	}
	return append(down, up...)
}

func scan(adapter *bluetooth.Adapter) {
	seen := map[string]bool{}
	fmt.Println("scanning for 10 seconds...")
	go func() {
		time.Sleep(10 * time.Second)
		adapter.StopScan()
	}()
	err := adapter.Scan(func(a *bluetooth.Adapter, r bluetooth.ScanResult) {
		if !isDongle(r, "") || seen[r.Address.String()] {
			return
		}
		seen[r.Address.String()] = true
		fmt.Printf("%s  %-14s RSSI %d\n", r.Address.String(), r.LocalName(), r.RSSI)
	})
	check(err)
	if len(seen) == 0 {
		fmt.Println("none found")
	}
}

func ping(s *session, n int) {
	var total time.Duration
	for i := 0; i < n; i++ {
		payload := []byte(fmt.Sprintf("%08d", i))
		start := time.Now()
		check(s.send(proto.Ping(payload)))
		for {
			ev, err := wait[any](s, 5*time.Second)
			check(err)
			if p, ok := ev.(proto.Pong); ok && string(p) == string(payload) {
				break
			}
			s.handle(ev)
		}
		rtt := time.Since(start)
		total += rtt
		fmt.Printf("%d: %v\n", i, rtt.Round(100*time.Microsecond))
	}
	fmt.Printf("average %v\n", (total / time.Duration(n)).Round(100*time.Microsecond))
	check(s.drain(5 * time.Second))
}

// calibrate homes to the top left corner, then moves by counts at a fixed
// step and interval, and asks where the pointer ended up.
func calibrate(s *session, cfg proto.PointerConfig, counts int) {
	check(s.send(cfg.Record(), proto.Home(proto.CornerTopLeft)))
	step := int(cfg.Step)
	var recs []proto.Record
	for done := 0; done < counts; done += step {
		n := min(step, counts-done)
		recs = append(recs, proto.Move(int16(n), int16(n)))
	}
	check(s.send(recs...))
	check(s.drain(60 * time.Second))
	fmt.Printf("moved %d counts right and down from the top left corner, %d per report every %d ms.\n",
		counts, step, cfg.IntervalMS)
	fmt.Print("Take a screenshot on the phone and enter the pointer's position in points (pixels / scale), as X Y: ")
	var x, y float64
	if _, err := fmt.Fscan(bufio.NewReader(os.Stdin), &x, &y); err != nil {
		log.Fatal(err)
	}
	gx, gy := x/float64(counts), y/float64(counts)
	fmt.Printf("gain: %.3f points per count across, %.3f down\n", gx, gy)
	fmt.Printf("try: hiddongle -gain %.3f -step %d -interval %d screen W H\n", (gx+gy)/2, step, cfg.IntervalMS)
}

func demo(s *session) {
	steps := []struct {
		what string
		recs []proto.Record
	}{
		{"Home screen (consumer AC Home)", []proto.Record{proto.Consumer(hidkey.ConsumerHome, true), proto.Consumer(hidkey.ConsumerHome, false)}},
		{"Spotlight (Cmd+Space)", comboRecords("cmd+space")},
		{"typing", []proto.Record{proto.Text("Notes")}},
		{"Escape", comboRecords("esc")},
		{"Home screen again", []proto.Record{proto.Consumer(hidkey.ConsumerHome, true), proto.Consumer(hidkey.ConsumerHome, false)}},
	}
	for _, st := range steps {
		fmt.Println(st.what)
		check(s.send(st.recs...))
		check(s.drain(10 * time.Second))
		time.Sleep(1500 * time.Millisecond)
	}
}

func defaultKeyFile() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "hid-dongle.key"
	}
	return filepath.Join(dir, "remohop", "hid-dongle.key")
}

func saveKey(path string, key [proto.KeyLen]byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(hex.EncodeToString(key[:])+"\n"), 0o600)
}

func loadKey(path string) ([proto.KeyLen]byte, error) {
	var key [proto.KeyLen]byte
	b, err := os.ReadFile(path)
	if err != nil {
		return key, err
	}
	k, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(k) != proto.KeyLen {
		return key, errors.New("the key file is damaged")
	}
	copy(key[:], k)
	return key, nil
}

func need(args []string, n int) {
	if len(args) < n {
		flag.Usage()
		os.Exit(2)
	}
}

func atoi(s string) int {
	v, err := strconv.Atoi(s)
	check(err)
	return v
}

// frac turns "0.5" into 32768: a fraction of the screen, 0 to 1.
func frac(s string) uint16 {
	v, err := strconv.ParseFloat(s, 64)
	check(err)
	if v < 0 || v > 1 {
		log.Fatalf("%s: positions are fractions of the screen, 0 to 1", s)
	}
	return uint16(v*65535 + 0.5)
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
