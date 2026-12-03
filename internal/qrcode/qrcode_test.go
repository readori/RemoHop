package qrcode

import (
	"strings"
	"testing"
)

func TestRows(t *testing.T) {
	uri := "otpauth://totp/RemoHop:test?secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ&issuer=RemoHop&algorithm=SHA1&digits=6&period=30"
	rows, err := Rows(uri)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) < 21 || (len(rows)-17)%4 != 0 {
		t.Fatalf("size %d is not a QR version size", len(rows))
	}
	for _, r := range rows {
		if len(r) != len(rows) || strings.Trim(r, "01") != "" {
			t.Fatalf("row %q", r)
		}
	}
	// The three finder patterns: a dark 7x7 ring in each corner but the
	// bottom right.
	n := len(rows)
	for _, c := range [][2]int{{0, 0}, {n - 7, 0}, {0, n - 7}} {
		for i := 0; i < 7; i++ {
			if rows[c[1]][c[0]+i] != '1' || rows[c[1]+6][c[0]+i] != '1' || rows[c[1]+i][c[0]] != '1' || rows[c[1]+i][c[0]+6] != '1' {
				t.Fatalf("no finder pattern at %v", c)
			}
		}
	}
	term, err := Terminal(uri)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(term, "\n"); lines != (n+2*quiet+1)/2 {
		t.Fatalf("%d lines for %d modules", lines, n)
	}
}

// The margin is the standard's 4 modules, and the code of a usual setup
// URI takes 25 lines: with the prompt under it, a 26-line window shows
// both (a 24-line one needs a scroll; the margin matters more).
func TestTerminalSize(t *testing.T) {
	if quiet != 4 {
		t.Fatalf("quiet zone %d modules, want 4", quiet)
	}
	uri := "otpauth://totp/RemoHop:Mikes-MacBook-Pro?algorithm=SHA1&digits=6&issuer=RemoHop&period=30&secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	term, err := Terminal(uri)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(term, "\n"); lines != 25 {
		t.Fatalf("the code takes %d lines, want 25", lines)
	}
	// The top and bottom margin rows, and the left and right margin
	// columns, are all light: 4 modules is 2 full lines above and below
	// and 4 cells either side.
	rows := strings.Split(strings.TrimSuffix(term, "\n"), "\n")
	for _, i := range []int{0, 1, len(rows) - 2, len(rows) - 1} {
		body := strings.TrimSuffix(strings.TrimPrefix(rows[i], "\x1b[30;107m"), "\x1b[0m")
		if strings.Trim(body, " ") != "" {
			t.Fatalf("margin line %d is not blank: %q", i, body)
		}
	}
	for i, r := range rows {
		body := []rune(strings.TrimSuffix(strings.TrimPrefix(r, "\x1b[30;107m"), "\x1b[0m"))
		if string(body[:4]) != "    " || string(body[len(body)-4:]) != "    " {
			t.Fatalf("line %d has no 4-cell margin: %q", i, string(body))
		}
	}
}
