package auth

import (
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestRestartPairing(t *testing.T) {
	s := OpenTokenStore(filepath.Join(t.TempDir(), TokensFile))
	key, _, _ := ed25519.GenerateKey(nil)
	other, _, _ := ed25519.GenerateKey(nil)
	paired, err := s.Mint("laptop", key)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.MintRestart(key, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Not a paired device; the ordinary pairing of the same key stays.
	if toks, _ := s.List(); len(toks) != 1 || toks[0].ID != paired.ID {
		t.Fatalf("List: %+v", toks)
	}
	if _, ok, _ := s.Lookup(tok.ID); !ok {
		t.Fatal("a fresh restart pairing is not found")
	}
	// An older version takes it for an orphan: its parent is no entry.
	all, _ := s.load()
	for _, e := range all {
		if e.ID == tok.Parent {
			t.Fatal("the restart pairing's parent exists")
		}
	}
	// Another key cannot use it; its key can, once.
	if _, err := s.Use(tok.ID, other); !errors.Is(err, ErrRestartPairingUsed) {
		t.Fatalf("use by another key: %v", err)
	}
	if restart, err := s.Use(tok.ID, key); err != nil || !restart {
		t.Fatalf("use: %v %v", restart, err)
	}
	if _, err := s.Use(tok.ID, key); err == nil {
		t.Fatal("used twice")
	}
	if restart, err := s.Use(paired.ID, key); err != nil || restart {
		t.Fatalf("an ordinary pairing after use: %v %v", restart, err)
	}

	// Expired: not found, not usable, and pruned.
	old, err := s.MintRestart(key, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if _, ok, _ := s.Lookup(old.ID); ok {
		t.Fatal("an expired restart pairing is found")
	}
	if _, err := s.Use(old.ID, key); err == nil {
		t.Fatal("an expired restart pairing was used")
	}
	if err := s.PruneExpired(); err != nil {
		t.Fatal(err)
	}
	all, _ = s.load()
	if len(all) != 1 || all[0].ID != paired.ID {
		t.Fatalf("after pruning: %+v", all)
	}
}
