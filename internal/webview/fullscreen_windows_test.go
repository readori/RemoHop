package webview

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/jchv/go-webview2/pkg/edge"
	"golang.org/x/sys/windows"
)

// vtblSlot is the slot number of method name in the method table of
// go-webview2's COM interface type iface (a struct whose first field
// points to its table).
func vtblSlot(t *testing.T, iface any, name string) int {
	t.Helper()
	vt := reflect.TypeOf(iface).Elem().Field(0).Type.Elem()
	f, ok := vt.FieldByName(name)
	if !ok || len(f.Index) != 1 {
		t.Fatalf("%s has no method %s", vt, name)
	}
	return int(f.Offset / unsafe.Sizeof(uintptr(0)))
}

// The slots called by number are where go-webview2's tables, which follow
// WebView2.h, have those methods.
func TestFullScreenSlots(t *testing.T) {
	for _, c := range []struct {
		iface any
		name  string
		slot  int
	}{
		{(*edge.ICoreWebView2Controller)(nil), "GetCoreWebView2", slotControllerCoreWebView2},
		{(*edge.ICoreWebView2Controller)(nil), "PutZoomFactor", slotPutZoomFactor},
		{(*edge.ICoreWebView2)(nil), "AddContainsFullScreenElementChanged", slotAddContainsFullScreenElementChanged},
		{(*edge.ICoreWebView2)(nil), "GetContainsFullScreenElement", slotContainsFullScreenElement},
	} {
		if got := vtblSlot(t, c.iface, c.name); got != c.slot {
			t.Errorf("%s is slot %d, the code calls slot %d", c.name, got, c.slot)
		}
	}
}

// The handler answers for IUnknown and its own interface only, counts its
// references, and stays reachable until the last one is released.
func TestFSHandlerRefs(t *testing.T) {
	h := newFSHandler(1)
	live := func() bool {
		fsMu.Lock()
		defer fsMu.Unlock()
		_, ok := fsLive[h]
		return ok
	}
	var out unsafe.Pointer
	for _, iid := range []windows.GUID{iidIUnknown, iidFullScreenHandler} {
		if r := fsQueryInterface(h, &iid, &out); r != sOK || out != unsafe.Pointer(h) {
			t.Errorf("QueryInterface(%v) = %#x, %p", iid, r, out)
		}
	}
	other := windows.GUID{Data1: 1}
	if r := fsQueryInterface(h, &other, &out); r != eNoInterface || out != nil {
		t.Errorf("QueryInterface(other) = %#x, %p; want E_NOINTERFACE, nil", r, out)
	}
	if r := fsQueryInterface(h, &other, nil); r != ePointer {
		t.Errorf("QueryInterface(nil out) = %#x; want E_POINTER", r)
	}
	// One reference from newFSHandler, two from QueryInterface.
	if r := fsRelease(h); r != 2 || !live() {
		t.Fatalf("Release = %d, live %v", r, live())
	}
	fsAddRef(h)
	for want := uintptr(3); want > 0; want-- {
		if r := fsRelease(h); r != want-1 {
			t.Fatalf("Release = %d, want %d", r, want-1)
		}
	}
	if live() {
		t.Error("a handler without references is still held")
	}
}
