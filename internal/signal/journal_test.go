package signal

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// failHalf makes the next journal writes put half of their bytes into the
// file and fail, as a write to a full disk does, until the returned
// function is called.
func failHalf(t *testing.T) (restore func()) {
	t.Helper()
	old := journalWrite
	journalWrite = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b[:len(b)/2])
		return n, syscall.ENOSPC
	}
	done := false
	restore = func() {
		if !done {
			journalWrite, done = old, true
		}
	}
	t.Cleanup(restore)
	return restore
}

// TestJournalSurvivesFailedWrite: a journal write that fails part way
// leaves nothing behind. The piece it left used to stay: the next line was
// glued to it, and the server did not start again ("corrupt journal at
// line N") until someone repaired the file by hand (audit, 2026-12).
func TestJournalSurvivesFailedWrite(t *testing.T) {
	const day = 24 * time.Hour
	offline := func(string) bool { return false }

	t.Run("ids", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), idsFile)
		s, err := openStore(path, 100, 90*day)
		if err != nil {
			t.Fatal(err)
		}
		a, b, c, d, e := newIdentity(t), newIdentity(t), newIdentity(t), newIdentity(t), newIdentity(t)
		ida, _, err := s.assign(a.Public(), offline)
		if err != nil {
			t.Fatal(err)
		}
		restore := failHalf(t)
		if _, _, err := s.assign(b.Public(), offline); err == nil {
			t.Fatal("an ID was assigned although its line could not be written")
		}
		restore()
		idc, _, err := s.assign(c.Public(), offline)
		if err != nil {
			t.Fatal(err)
		}
		// The same on the file as a compaction leaves it open (for append).
		if err := s.compact(); err != nil {
			t.Fatal(err)
		}
		restore = failHalf(t)
		if _, _, err := s.assign(d.Public(), offline); err == nil {
			t.Fatal("an ID was assigned although its line could not be written")
		}
		restore()
		ide, _, err := s.assign(e.Public(), offline)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.close(); err != nil {
			t.Fatal(err)
		}

		s, err = openStore(path, 100, 90*day)
		if err != nil {
			t.Fatalf("the journal does not load after a failed write: %v", err)
		}
		defer s.close()
		for _, want := range []struct {
			key []byte
			id  string
		}{{a.Public(), ida}, {c.Public(), idc}, {e.Public(), ide}} {
			if id, ok := s.lookup(want.key); !ok || id != want.id {
				t.Errorf("after the restart an ID is %q (%v), want %q", id, ok, want.id)
			}
		}
		for _, k := range [][]byte{b.Public(), d.Public()} {
			if id, ok := s.lookup(k); ok {
				t.Errorf("an ID whose line was not written is there after the restart: %s", id)
			}
		}
	})

	t.Run("accounts", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), accountsFile)
		s, err := openAccountStore(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		email := func(name string) []byte { h := sha256.Sum256([]byte(name)); return h[:] }
		login := func(name string) error {
			_, err := s.login(email(name), newIdentity(t).Public(), []byte("token-"+name+"-0123456789abcdef"), "dev", "linux", "192.0.2.1")
			return err
		}
		if err := login("a@example.com"); err != nil {
			t.Fatal(err)
		}
		restore := failHalf(t)
		if err := login("b@example.com"); err == nil {
			t.Fatal("a login was recorded although its line could not be written")
		}
		restore()
		if err := login("c@example.com"); err != nil {
			t.Fatal(err)
		}
		if err := s.close(); err != nil {
			t.Fatal(err)
		}
		s, err = openAccountStore(path, 100)
		if err != nil {
			t.Fatalf("the journal does not load after a failed write: %v", err)
		}
		defer s.close()
		if n := len(s.byEmail); n != 2 {
			t.Errorf("%d accounts after the restart, want the 2 whose lines were written", n)
		}
	})
}
