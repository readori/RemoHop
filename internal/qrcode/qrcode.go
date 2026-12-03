// Package qrcode draws QR codes for the setup of the two-step check
// (docs/design/host-totp.md): on a terminal, and as a module matrix that a
// page paints itself. The encoding is rsc.io/qr's (BSD 3-clause, pure Go).
package qrcode

import (
	"strings"

	"rsc.io/qr"
)

// quiet is the margin in modules around the code on a terminal. The
// standard asks for 4; 2 is what phone cameras need off a screen, and it
// keeps the code of a setup URI (41 modules) at 23 lines, so that it and
// the prompt under it fit in a 24-line terminal. Terminal paints it bright
// white whatever the terminal's own colours.
const quiet = 2

// Rows encodes text at error correction level L and returns the modules as
// rows of '1' (dark) and '0' (light), without the quiet zone. L (7 %) is
// enough for a code shown on a screen, which nothing smudges, and keeps
// the code small: 41 modules for a setup URI where M needs 45.
func Rows(text string) ([]string, error) {
	c, err := qr.Encode(text, qr.L)
	if err != nil {
		return nil, err
	}
	rows := make([]string, c.Size)
	var b strings.Builder
	for y := 0; y < c.Size; y++ {
		b.Reset()
		for x := 0; x < c.Size; x++ {
			if c.Black(x, y) {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
		}
		rows[y] = b.String()
	}
	return rows, nil
}

// Terminal draws text's QR code for a terminal, two modules per character
// cell with half blocks. Colours are set explicitly, black on bright white
// (plain white is grey in many terminal themes), so the code reads the
// right way round, with enough contrast, on dark and light terminals.
func Terminal(text string) (string, error) {
	rows, err := Rows(text)
	if err != nil {
		return "", err
	}
	n := len(rows) + 2*quiet
	dark := func(x, y int) bool {
		x, y = x-quiet, y-quiet
		return y >= 0 && y < len(rows) && x >= 0 && x < len(rows) && rows[y][x] == '1'
	}
	var b strings.Builder
	for y := 0; y < n; y += 2 {
		b.WriteString("\x1b[30;107m")
		for x := 0; x < n; x++ {
			top, bottom := dark(x, y), y+1 < n && dark(x, y+1)
			switch {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteByte(' ')
			}
		}
		b.WriteString("\x1b[0m\n")
	}
	return b.String(), nil
}
