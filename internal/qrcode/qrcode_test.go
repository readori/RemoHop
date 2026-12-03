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

// The code of a setup URI and the prompt under it fit in a 24-line
// terminal.
func TestTerminalFits24Lines(t *testing.T) {
	uri := "otpauth://totp/RemoHop:Mikes-MacBook-Pro?algorithm=SHA1&digits=6&issuer=RemoHop&period=30&secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	term, err := Terminal(uri)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(term, "\n"); lines+1 > 24 {
		t.Fatalf("the code takes %d lines; with the prompt that is more than 24", lines)
	}
}
