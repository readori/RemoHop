package hostd

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A host writes its status file whenever something changes, and others read
// it at any moment to learn whether a host runs here. On Windows a read
// fails while the file is being replaced. That was taken for "no host", and
// a second one started on the same identity.
func TestStatusReadWhileWritten(t *testing.T) {
	dir := t.TempDir()
	st := Status{PID: os.Getpid(), ID: "555666777"}
	if err := writeStatus(dir, st); err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan int)
	go func() {
		n := 0
		defer func() { done <- n }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := writeStatus(dir, st); err != nil {
				t.Errorf("write: %v", err)
				return
			}
			n++
		}
	}()
	var reads, failed int
	var last error
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); reads++ {
		if _, err := os.ReadFile(filepath.Join(dir, statusFile)); err != nil {
			failed, last = failed+1, err
		}
		if got, err := ReadStatus(dir); err != nil || got == nil || got.ID != st.ID {
			t.Errorf("read %d: %+v, %v", reads, got, err)
			break
		}
	}
	close(stop)
	t.Logf("RESULT status file: %d writes; %d of %d plain reads failed (%v)", <-done, failed, reads, last)
}
