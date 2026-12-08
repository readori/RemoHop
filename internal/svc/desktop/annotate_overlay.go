package desktop

import (
	"bufio"
	"fmt"
	"image"
	"io"
	"strings"

	"github.com/readori/RemoHop/internal/inject"
)

// What the Windows and macOS overlays (annotate_windows.go,
// annotate_darwin.go) do that does not need the platform, here so that it
// is tested everywhere.

// annotMonitorParts splits r (screen pixels) over monitors: part i is the
// piece of r on monitor i, empty where r misses it. Without monitors r is
// one part. A piece of r that is on no monitor is in no part.
func annotMonitorParts(r image.Rectangle, monitors []image.Rectangle) []image.Rectangle {
	if len(monitors) == 0 {
		return []image.Rectangle{r}
	}
	out := make([]image.Rectangle, len(monitors))
	for i, m := range monitors {
		out[i] = r.Intersect(m)
	}
	return out
}

// annotToBGRA copies part of img (premultiplied RGBA) into dst as a
// top-down picture of part's size with premultiplied BGRA pixels, what a
// Windows 32-bit DIB with per-pixel alpha holds.
func annotToBGRA(dst []byte, img *image.RGBA, part image.Rectangle) {
	w := part.Dx()
	for y := part.Min.Y; y < part.Max.Y; y++ {
		src := img.Pix[img.PixOffset(part.Min.X, y):][: w*4 : w*4]
		row := dst[(y-part.Min.Y)*w*4:][: w*4 : w*4]
		for i := 0; i < len(src); i += 4 {
			row[i], row[i+1], row[i+2], row[i+3] = src[i+2], src[i+1], src[i], src[i+3]
		}
	}
}

// annotFrame is where the macOS overlay shows a picture: its window's
// frame in global points (origin at the main display's top-left, y down,
// as the injector's coordinates) and the picture's size in pixels.
type annotFrame struct {
	X, Y, W, H float64
	PW, PH     int
}

// macOverlayFrame is the frame of the pixels r of display g (counted from
// its top-left, as the capture's area is on macOS).
func macOverlayFrame(g inject.DisplayGeometry, r image.Rectangle) annotFrame {
	sx, sy := 1.0, 1.0
	if g.PixelWidth > 0 && g.PixelHeight > 0 && g.Width > 0 && g.Height > 0 {
		sx, sy = g.Width/float64(g.PixelWidth), g.Height/float64(g.PixelHeight)
	}
	return annotFrame{
		X: g.X + float64(r.Min.X)*sx, Y: g.Y + float64(r.Min.Y)*sy,
		W: float64(r.Dx()) * sx, H: float64(r.Dy()) * sy,
		PW: r.Dx(), PH: r.Dy(),
	}
}

// appKitY is the bottom edge, in AppKit's coordinates (origin at the main
// display's bottom-left, y up), of a rectangle whose top is y and height
// h in global points; mainH is the main display's height in points.
func appKitY(mainH, y, h float64) float64 { return mainH - y - h }

// annotMaxSide bounds each side of a picture sent to the macOS overlay,
// so that a bad header cannot make it allocate without bound.
const annotMaxSide = 16384

// writeAnnotShow sends the macOS overlay a picture: a "show" line with its
// frame, then its pixels (premultiplied RGBA, rows without padding).
func writeAnnotShow(w io.Writer, f annotFrame, img *image.RGBA) error {
	if f.PW != img.Rect.Dx() || f.PH != img.Rect.Dy() {
		return fmt.Errorf("a %dx%d frame for a %dx%d picture", f.PW, f.PH, img.Rect.Dx(), img.Rect.Dy())
	}
	bw := bufio.NewWriterSize(w, 1<<16)
	fmt.Fprintf(bw, "show %g %g %g %g %d %d\n", f.X, f.Y, f.W, f.H, f.PW, f.PH)
	for y := img.Rect.Min.Y; y < img.Rect.Max.Y; y++ {
		i := img.PixOffset(img.Rect.Min.X, y)
		if _, err := bw.Write(img.Pix[i : i+f.PW*4]); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// readAnnotCommand reads the macOS overlay's next command from the host:
// "show" with its frame and pixels, or another word on a line of its own.
func readAnnotCommand(r *bufio.Reader) (cmd string, f annotFrame, pix []byte, err error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", f, nil, err
	}
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "show ") {
		return line, f, nil, nil
	}
	if _, err := fmt.Sscanf(line, "show %g %g %g %g %d %d", &f.X, &f.Y, &f.W, &f.H, &f.PW, &f.PH); err != nil {
		return "", f, nil, fmt.Errorf("bad show line %q: %v", line, err)
	}
	if f.PW <= 0 || f.PH <= 0 || f.PW > annotMaxSide || f.PH > annotMaxSide || !(f.W > 0) || !(f.H > 0) {
		return "", f, nil, fmt.Errorf("bad picture size in %q", line)
	}
	pix = make([]byte, f.PW*f.PH*4)
	if _, err := io.ReadFull(r, pix); err != nil {
		return "", f, nil, err
	}
	return "show", f, pix, nil
}
