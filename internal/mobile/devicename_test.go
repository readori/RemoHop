package mobile

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/svc/sysinfo"
)

func TestAppleModel(t *testing.T) {
	for id, want := range map[string]string{
		"iPhone15,2":  "iPhone 14 Pro",
		"iPhone17,5":  "iPhone 16e",
		"iPhone12,8":  "iPhone SE (2nd generation)",
		"iPhone99,1":  "iPhone", // newer than the table
		"iPad13,4":    "iPad",
		"iPod9,1":     "iPod touch",
		"iPhone":      "",
		"Pixel 8":     "",
		"iPhone15,2x": "",
	} {
		got, ok := appleModel(id)
		if ok != (want != "") || got != want {
			t.Errorf("appleModel(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
}

// TestDeviceNameReachesHost: the name the app passes is the device name a
// host's approval prompt shows when the phone logs in (it was empty, so
// hosts showed "Unnamed device" for every phone); the "name" setting wins.
func TestDeviceNameReachesHost(t *testing.T) {
	d := initDir(t)
	t.Cleanup(func() { SetDeviceName("") })
	asked := make(chan hostd.Approval, 4)
	var h *hostd.Host
	h, err := hostd.New(hostd.Config{Dir: t.TempDir(), Listen: "127.0.0.1:0", Password: hostPassword,
		Locals: func() []netip.Addr { return nil }, Overrides: &hostd.Overrides{AskAll: true},
		OnApproval: func(a hostd.Approval) {
			asked <- a
			h.Decide(a.N, false)
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	login := func() string {
		t.Helper()
		lctx, lcancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer lcancel()
		if c, err := dial.Dial(lctx, h.Addr().String(), dial.Options{Dir: d, Password: hostPassword}); err == nil {
			c.Close()
			t.Fatal("the login was not asked about")
		}
		select {
		case a := <-asked:
			return a.Device
		default:
			t.Fatal("no approval was asked for")
		}
		return ""
	}

	SetDeviceName("iPhone15,2")
	if got := login(); got != "iPhone 14 Pro" {
		t.Errorf("the host saw device %q, want the model's name", got)
	}
	if l := pairLabel(); l != "iPhone 14 Pro" {
		t.Errorf("pair label %q", l)
	}
	SetDeviceName("Pixel 8 Pro")
	if got := login(); got != "Pixel 8 Pro" {
		t.Errorf("the host saw device %q", got)
	}
	if err := config.Set(hostd.SettingName, "Kitchen phone"); err != nil {
		t.Fatal(err)
	}
	if got := login(); got != "Kitchen phone" {
		t.Errorf("with a name set, the host saw device %q", got)
	}
}

func TestPhoneInfoName(t *testing.T) {
	SetDeviceName("iPhone15,3")
	defer SetDeviceName("")
	i := &sysinfo.Info{Hostname: "localhost"}
	phoneInfo(i)
	if !i.Display || i.Hostname == "localhost" || i.Hostname == "" {
		t.Fatalf("phone info %+v: want a screen and the phone's name", i)
	}
}
