// Package dxgi tells which Desktop Duplication output shows a monitor.
//
// ffmpeg's ddagrab names the screen it duplicates by output_idx: the
// index of an output of the default graphics adapter, in DXGI's order.
// That order is not the order in which the screenshot service numbers
// monitors (primary first), and a monitor on another adapter (the second
// GPU of a laptop, a USB display) has no index at all. Outputs lists the
// default adapter's outputs, and Index finds a monitor among them by its
// place on the virtual desktop.
package dxgi

import "image"

// Index is the index in outs of the output that covers exactly r (a
// monitor, in virtual-desktop pixels), or -1 if none does.
func Index(outs []image.Rectangle, r image.Rectangle) int {
	if r.Empty() {
		return -1
	}
	for i, o := range outs {
		if o == r {
			return i
		}
	}
	return -1
}
