package mobile

import "testing"

// noteReadmit records a readmission before the owner's answer lets the
// device in, and its undo puts back what was there, unless it changed.
func TestNoteReadmitUndo(t *testing.T) {
	r := &hostState{readmit: map[string]readmission{}}
	undo := r.noteReadmit("dev", "Pixel", true)
	if c, ok := r.readmit["dev"]; !ok || !c.control {
		t.Fatalf("not noted: %+v %v", c, ok)
	}
	undo()
	if _, ok := r.readmit["dev"]; ok {
		t.Fatal("undo left a readmission that was not there before")
	}

	r.readmit["dev"] = readmission{control: false, label: "Pixel"}
	undo = r.noteReadmit("dev", "", true)
	undo()
	if c := r.readmit["dev"]; c.control || c.label != "Pixel" {
		t.Fatalf("undo did not restore the earlier readmission: %+v", c)
	}

	undo = r.noteReadmit("dev", "", true)
	r.setReadmit("dev", "Pixel 2", false) // changed since: undo leaves it
	undo()
	if c := r.readmit["dev"]; c.label != "Pixel 2" {
		t.Fatalf("undo overwrote a later change: %+v", c)
	}

	if undo := r.noteReadmit("", "x", true); len(r.readmit) != 1 {
		t.Fatal("an empty identity was noted")
	} else {
		undo()
	}
}
