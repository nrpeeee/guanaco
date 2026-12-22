//go:build windows

package main

import (
	"bytes"
	"runtime"
	"testing"
)

func TestDPAPIRoundTrip(t *testing.T) {
	for _, plain := range [][]byte{[]byte("x"), []byte(`{"openai":"sk-test-1234567890"}`), bytes.Repeat([]byte("k"), 1<<16)} {
		sealed, err := seal(plain, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(plain) >= 16 && bytes.Contains(sealed, plain) { // a 1-byte value can appear in a blob by chance
			t.Fatal("sealed data contains the plaintext")
		}
		runtime.GC() // the blobs must survive collection mid-call; shake out lifetime bugs
		got, err := unseal(sealed, "")
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("round trip failed: %v", err)
		}
	}
	if _, err := unseal(nil, ""); err == nil {
		t.Fatal("empty input must be rejected")
	}
	if _, err := unseal([]byte("garbage garbage garbage"), ""); err == nil {
		t.Fatal("garbage must be rejected")
	}
}
