package desktop

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Drawing on the host's screen. A viewer with control draws strokes (a
// pen, an arrow, a highlight) that the host shows over its own screen in a
// window that lets every click through. The window is on the screen, so
// the capture sees it too: the viewer that drew, other viewers and
// recordings all get the strokes with the picture, and nothing about them
// travels with the video.
//
// Like privacy mode, the drawing is host-wide and the sessions are not:
// each session has its own layer of strokes, which only it can add to,
// undo or clear, and the host shows every layer at once. A session's
// layer goes when the session ends or loses control, and every layer goes
// when a session's captured area changes (another monitor, another
// resolution), since the points are fractions of that area.

// annotPlatform says whether this host can show a drawing now: a function
// that opens an overlay on the display the session captures when it can,
// else why not. A variable so that tests can replace it.
var annotPlatform = platformAnnot

// annotOpen opens an overlay on the display of spec.
type annotOpen func(spec captureSpec) (annotOverlay, error)

// annotOverlay shows a drawing over the host's screen without taking its
// input. Only the hub's draw loop calls it, one call at a time.
type annotOverlay interface {
	// show puts img on the screen at img.Rect (screen pixels),
	// replacing what was shown before. img is premultiplied RGBA: a
	// transparent pixel shows the screen under it.
	show(img *image.RGBA) error
	// close takes the overlay off the screen.
	close()
}

// annotUnsupported is why drawing on the screen is not available on this
// host now, "" when it is.
func annotUnsupported() string {
	annot.mu.Lock()
	platform := annotPlatform
	annot.mu.Unlock()
	_, why := platform()
	return why
}

// Limits per session: a viewer cannot make the host hold or draw without
// bound.
const (
	annotMaxStrokes = 200
	annotMaxPoints  = 20000
)

// annotRedrawGap is the shortest time between two redraws: the pieces of
// a stroke come in faster than the screen needs to change.
var annotRedrawGap = 30 * time.Millisecond

// annotStroke is one stroke, its points in fractions of its layer's area.
type annotStroke struct {
	id    uint32
	tool  string
	color color.RGBA
	width float64
	pts   [][2]float64
	final bool
}

// annotLayer is one session's strokes, in the order drawn.
type annotLayer struct {
	// seq orders the layers: older layers are drawn first.
	seq int
	// area is the session's captured area in screen pixels, which the
	// points are fractions of; spec is where it is shown.
	area    image.Rectangle
	spec    captureSpec
	strokes []*annotStroke
	points  int
}

// annotHub holds every session's layer and keeps the overlay showing them.
type annotHub struct {
	mu     sync.Mutex
	layers map[any]*annotLayer
	seq    int
	// version counts changes; drawn is the version on the screen.
	// drawing says the draw loop runs.
	version, drawn uint64
	drawing        bool
	// err is why the overlay could not show the last change, for the
	// next annotate control to report (once).
	err error
	// overlay is the overlay on the screen, nil while nothing is
	// drawn. Only the draw loop uses it (there is at most one at a
	// time, and mu hands it from one to the next).
	overlay annotOverlay
}

// annot is the host's one hub.
var annot annotHub

// apply runs one annotate control of holder, whose session captures area
// of spec's display.
func (a *annotHub) apply(holder any, area image.Rectangle, spec captureSpec, ann Annotation) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if open, why := annotPlatform(); open == nil {
		if why == "" {
			why = "drawing on the screen is not supported on this host"
		}
		return errors.New(why)
	}
	// The pieces of a stroke before its last are not answered (see
	// Session.Annotate): the error waits for one that is.
	if err := a.err; err != nil && (ann.Op != AnnotStroke || ann.Final) {
		a.err = nil
		return err
	}
	l := a.layers[holder]
	if l != nil && l.area != area {
		a.clearAll()
		l = nil
	}
	switch ann.Op {
	case AnnotClear:
		if l != nil {
			delete(a.layers, holder)
			a.changed()
		}
		return nil
	case AnnotUndo:
		if l != nil && len(l.strokes) > 0 {
			last := l.strokes[len(l.strokes)-1]
			l.strokes = l.strokes[:len(l.strokes)-1]
			l.points -= len(last.pts)
			a.changed()
		}
		return nil
	case AnnotStroke:
	default:
		return fmt.Errorf("annotate: unknown op %q", ann.Op)
	}
	var s *annotStroke
	if l != nil {
		for _, t := range slices.Backward(l.strokes) {
			if t.id == ann.ID {
				s = t
				break
			}
		}
	}
	if s != nil && s.final {
		return fmt.Errorf("annotate: stroke %d is already complete", ann.ID)
	}
	points := len(ann.Pts)
	if l != nil {
		points += l.points
	}
	if points > annotMaxPoints {
		return fmt.Errorf("annotate: at most %d points can be drawn at once; undo or clear some first", annotMaxPoints)
	}
	if s == nil {
		if l != nil && len(l.strokes) >= annotMaxStrokes {
			return fmt.Errorf("annotate: at most %d strokes can be drawn at once; undo or clear some first", annotMaxStrokes)
		}
		col, err := parseAnnotColor(ann.Color)
		if err != nil {
			return err
		}
		if l == nil {
			if a.layers == nil {
				a.layers = map[any]*annotLayer{}
			}
			a.seq++
			l = &annotLayer{seq: a.seq, area: area, spec: spec}
			a.layers[holder] = l
		}
		s = &annotStroke{id: ann.ID, tool: ann.Tool, color: col, width: min(max(ann.Width, 1), annotMaxWidth)}
		l.strokes = append(l.strokes, s)
	}
	s.pts = append(s.pts, ann.Pts...)
	l.points += len(ann.Pts)
	s.final = ann.Final
	if len(ann.Pts) > 0 {
		a.changed()
	}
	return nil
}

// setArea tells the hub the area holder's session captures now: if its
// strokes were drawn on another, every layer is cleared.
func (a *annotHub) setArea(holder any, area image.Rectangle) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l := a.layers[holder]; l != nil && l.area != area {
		a.clearAll()
	}
}

// release clears holder's layer (its session ended or lost control).
func (a *annotHub) release(holder any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.layers[holder]; ok {
		delete(a.layers, holder)
		a.changed()
	}
}

// clearAll clears every layer (under a.mu).
func (a *annotHub) clearAll() {
	if len(a.layers) == 0 {
		return
	}
	slog.Info("desktop: the captured screen changed; the drawing on it was cleared")
	a.layers = nil
	a.changed()
}

// strokes counts holder's strokes.
func (a *annotHub) strokes(holder any) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l := a.layers[holder]; l != nil {
		return len(l.strokes)
	}
	return 0
}

// changed notes a change (under a.mu) and makes sure the draw loop runs.
func (a *annotHub) changed() {
	a.version++
	if !a.drawing {
		a.drawing = true
		go a.drawLoop()
	}
}

// annotView is a layer as the draw loop sees it: its own copy of the
// list, and of each stroke's points so far (points are only ever
// appended, so the copy shares them safely).
type annotView struct {
	area    image.Rectangle
	spec    captureSpec
	strokes []annotStroke
}

// snapshot copies the layers, oldest first (under a.mu).
func (a *annotHub) snapshot() []annotView {
	ls := make([]*annotLayer, 0, len(a.layers))
	for _, l := range a.layers {
		if len(l.strokes) > 0 {
			ls = append(ls, l)
		}
	}
	slices.SortFunc(ls, func(x, y *annotLayer) int { return x.seq - y.seq })
	out := make([]annotView, len(ls))
	for i, l := range ls {
		v := annotView{area: l.area, spec: l.spec, strokes: make([]annotStroke, len(l.strokes))}
		for j, s := range l.strokes {
			v.strokes[j] = *s
			v.strokes[j].pts = s.pts[:len(s.pts):len(s.pts)]
		}
		out[i] = v
	}
	return out
}

// drawLoop puts the latest drawing on the screen until there is nothing
// new to show, at most once per annotRedrawGap.
func (a *annotHub) drawLoop() {
	for {
		a.mu.Lock()
		if a.drawn == a.version {
			a.drawing = false
			a.mu.Unlock()
			return
		}
		version := a.version
		views := a.snapshot()
		// The package's variables are read under a.mu, where tests
		// change them.
		open, gap := annotPlatform, annotRedrawGap
		a.mu.Unlock()
		err := a.draw(open, views)
		if err != nil {
			slog.Warn("desktop: cannot show the drawing on the screen", "err", err)
		}
		a.mu.Lock()
		a.drawn = version
		if err != nil {
			a.err = fmt.Errorf("cannot show the drawing on the host's screen: %w", err)
		}
		a.mu.Unlock()
		time.Sleep(gap)
	}
}

// draw shows views, opening the overlay when there is something to show
// and closing it when there is nothing. A panic in the platform's code
// (a connection to the display that went away) must not take the host
// down: the overlay is given up and opened anew next time.
func (a *annotHub) draw(platform func() (annotOpen, string), views []annotView) (err error) {
	defer func() {
		if r := recover(); r != nil {
			a.overlay = nil
			err = fmt.Errorf("the overlay failed: %v", r)
		}
	}()
	img := renderAnnot(views)
	if img == nil {
		if a.overlay != nil {
			a.overlay.close()
			a.overlay = nil
		}
		return nil
	}
	if a.overlay == nil {
		open, why := platform()
		if open == nil {
			return errors.New(why)
		}
		ov, err := open(views[0].spec)
		if err != nil {
			return err
		}
		a.overlay = ov
	}
	if err := a.overlay.show(img); err != nil {
		a.overlay.close()
		a.overlay = nil
		return err
	}
	return nil
}

// specArea is the area spec captures, in screen pixels.
func specArea(spec captureSpec) image.Rectangle {
	return image.Rect(spec.x, spec.y, spec.x+spec.width, spec.y+spec.height)
}
