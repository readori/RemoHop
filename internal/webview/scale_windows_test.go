package webview

import "unsafe"

func init() {
	contentSize = func(w Window) (float64, float64) {
		ww := w.(*winWindow)
		var rc struct{ Left, Top, Right, Bottom int32 }
		pGetClientRect.Call(ww.hwnd, uintptr(unsafe.Pointer(&rc)))
		dip := 96 / float64(ww.app.dpi)
		return float64(rc.Right-rc.Left) * dip, float64(rc.Bottom-rc.Top) * dip
	}
	resize := func(width, height uintptr) func(Window) {
		return func(w Window) {
			pSetWindowPos.Call(w.(*winWindow).hwnd, 0, 0, 0, width, height, swpNoMove|swpNoZOrder)
		}
	}
	show := func(cmd uintptr) func(Window) {
		return func(w Window) { pShowWindow.Call(w.(*winWindow).hwnd, cmd) }
	}
	const maximize, minimize = 3, 6
	scaleSteps = []scaleStep{
		{"edge dragged out", resize(700, 520)},
		{"wide", resize(900, 400)},
		{"edge dragged in", resize(420, 300)},
		{"maximised", show(maximize)},
		{"full screen", func(w Window) { w.(*winWindow).setFullScreen(true) }},
		{"full screen ended", func(w Window) { w.(*winWindow).setFullScreen(false) }},
		{"restored", show(swRestore)},
		{"minimised and back", func(w Window) { show(minimize)(w); show(swRestore)(w) }},
	}
}
