package desktop

// displayChanged reports whether the area spec captures is no longer what
// the monitors ds cover: the monitor at the captured origin has another
// size now (a resolution change, a rotation, the display driver settling
// after boot), or, for the all-monitors view, their bounding box moved or
// grew. It says no when it cannot tell (no geometry, no monitors, no
// monitor at the captured origin any more): a capture that breaks on such
// a change still ends, and restarts, by itself.
func displayChanged(spec captureSpec, ds []DisplayInfo) bool {
	if spec.width <= 0 || spec.height <= 0 || len(ds) == 0 {
		return false
	}
	if spec.all {
		minX, minY, maxX, maxY := ds[0].X, ds[0].Y, ds[0].X+ds[0].Width, ds[0].Y+ds[0].Height
		for _, d := range ds[1:] {
			minX, minY = min(minX, d.X), min(minY, d.Y)
			maxX, maxY = max(maxX, d.X+d.Width), max(maxY, d.Y+d.Height)
		}
		return minX != spec.x || minY != spec.y || maxX-minX != spec.width || maxY-minY != spec.height
	}
	for _, d := range ds {
		if d.X == spec.x && d.Y == spec.y {
			return d.Width > 0 && d.Height > 0 && (d.Width != spec.width || d.Height != spec.height)
		}
	}
	return false
}
