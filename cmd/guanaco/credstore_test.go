package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCredStoreRejectsEmptyID(t *testing.T) {
	s, err := NewCredStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "   ", "\t\n"} {
		if s.Set(id, "key-aaaaaaaa") == nil {
			t.Errorf("id %q should be rejected", id)
		}
	}
	if err := s.Set("  openai ", "key-aaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("openai"); !ok {
		t.Fatal("ids should be stored trimmed")
	}
}

// Sealed data must fail closed if it is modified in any way.
func TestSealedDataDetectsTamperingAndTruncation(t *testing.T) {
	keys := t.TempDir()
	plain := []byte(`{"openai":"sk-test-1234567890"}`)
	sealed, err := seal(plain, keys)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := unseal(sealed, keys); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("round trip = %q, %v", got, err)
	}
	first := 0
	if runtime.GOOS == "windows" {
		// A DPAPI blob has header fields Windows ignores when decrypting; only its
		// payload and trailing signature are integrity-protected.
		first = len(sealed) - 32
	}
	for i := first; i < len(sealed); i++ { // flipping any protected byte must be noticed
		bad := append([]byte(nil), sealed...)
		bad[i] ^= 0x01
		if got, err := unseal(bad, keys); err == nil {
			t.Fatalf("flipping byte %d went unnoticed (got %q)", i, got)
		}
	}
	for _, n := range []int{0, 1, 5, len(sealed) / 2, len(sealed) - 1} {
		if _, err := unseal(sealed[:n], keys); err == nil {
			t.Fatalf("a copy truncated to %d bytes was accepted", n)
		}
	}
}

func TestCredStoreUnreadableFileIsKeptAndReported(t *testing.T) {
	data, keys := t.TempDir(), t.TempDir()
	path := filepath.Join(data, credFile)
	junk := []byte("this is not a credentials file")
	if err := os.WriteFile(path, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewCredStore(data, keys)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Broken() {
		t.Fatal("an undecryptable file should be reported as broken")
	}
	if err := s.Set("openai", "key-aaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	if s.Broken() {
		t.Fatal("a successful save replaces the broken file")
	}
	if got, err := os.ReadFile(path + ".unreadable.bak"); err != nil || !bytes.Equal(got, junk) {
		t.Fatalf("original should be kept as .unreadable.bak (err=%v)", err)
	}
	s2, _ := NewCredStore(data, keys)
	if k, ok := s2.Get("openai"); !ok || k != "key-aaaaaaaa" {
		t.Fatalf("saved key not readable after restart: %q %v", k, ok)
	}
}

// If the save fails after the original was moved aside, it must be moved back.
func TestCredStoreFailedSaveRestoresUnreadableFile(t *testing.T) {
	data, keys := t.TempDir(), t.TempDir()
	path := filepath.Join(data, credFile)
	junk := []byte("not decryptable")
	os.WriteFile(path, junk, 0o600)
	s, _ := NewCredStore(data, keys)
	// Make the final rename fail so the save aborts after the original moved aside.
	defer func(f func(string, string) error) { replaceFileHook = f }(replaceFileHook)
	replaceFileHook = func(string, string) error { return errors.New("rename failed") }
	if err := s.Set("openai", "key-aaaaaaaa"); err == nil {
		t.Fatal("expected the save to fail")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, junk) {
		t.Fatalf("original file must be back in place after a failed save (err=%v)", err)
	}
	if _, err := os.Stat(path + ".unreadable.bak"); !os.IsNotExist(err) {
		t.Fatal("no backup should remain after a rolled-back save")
	}
	if !s.Broken() {
		t.Fatal("the broken state must survive a failed save")
	}
}
