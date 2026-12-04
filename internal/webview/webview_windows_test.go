package webview

import (
	"errors"
	"strings"
	"testing"

	"github.com/jchv/go-webview2/pkg/edge"
	"golang.org/x/sys/windows"
)

// fakeEmbedder stands for go-webview2's Chromium: embed runs Embed and
// then asks for the controller.
type fakeEmbedder struct {
	embed      func() bool
	controller *edge.ICoreWebView2Controller
}

func (f *fakeEmbedder) Embed(uintptr) bool                           { return f.embed() }
func (f *fakeEmbedder) GetController() *edge.ICoreWebView2Controller { return f.controller }

// What go-webview2 does when WebView2 reports a failure it does not see
// (its HRESULT check reads the result as an int64): it goes on with the
// nil controller and dereferences it.
func nilControllerPanic() bool {
	var c *edge.ICoreWebView2Controller
	_ = *c
	return true
}

func TestEmbedGuard(t *testing.T) {
	for _, c := range []struct {
		name  string
		f     *fakeEmbedder
		panic bool
	}{
		{"nil controller panic", &fakeEmbedder{embed: nilControllerPanic}, true},
		{"embed fails", &fakeEmbedder{embed: func() bool { return false }}, false},
		{"no controller", &fakeEmbedder{embed: func() bool { return true }}, false},
	} {
		err := embed(c.f, 0)
		if err == nil {
			t.Errorf("%s: no error", c.name)
			continue
		}
		if got := errors.Is(err, errWebViewPanic); got != c.panic {
			t.Errorf("%s: errors.Is(%v, errWebViewPanic) = %v, want %v", c.name, err, got, c.panic)
		}
	}
}

// After a panic in WebView2's start no other window tries it.
func TestNewWebViewAfterPanic(t *testing.T) {
	a := &winApp{webErr: errWebViewPanic}
	if _, err := a.newWebView(0, nil); !errors.Is(err, errWebViewPanic) {
		t.Errorf("newWebView = %v, want the earlier failure", err)
	}
}

// A data directory this process cannot write is reported as
// ErrUnavailable, naming the directory, before WebView2 is started.
func TestCheckDataDirNotWritable(t *testing.T) {
	dir := t.TempDir()
	if err := checkDataDir(dir); err != nil {
		t.Fatalf("checkDataDir of a writable directory: %v", err)
	}
	// Only SYSTEM may use it now, as an access list from another
	// elevation may leave it. The test still owns it, and the owner may
	// always put the list back.
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	setOnly(t, dir, system)
	t.Cleanup(func() {
		// Back to the user's full access, so that it can be removed.
		u, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			return
		}
		setOnly(t, dir, u.User.Sid)
	})
	err = checkDataDir(dir)
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), dir) {
		t.Errorf("checkDataDir = %v; want ErrUnavailable naming %s", err, dir)
	}
}

// setOnly gives dir a protected access list that lets only sid in.
func setOnly(t *testing.T, dir string, sid *windows.SID) {
	t.Helper()
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee:           windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeValue: windows.TrusteeValueFromSID(sid)},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}
