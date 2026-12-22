package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBlockedAddrIPv6Ranges(t *testing.T) {
	for _, s := range []string{"fec0::1", "64:ff9b::7f00:1", "64:ff9b:1::1", "::1", "fe80::1", "fd00::1", "10.0.0.1", "100.64.0.1", "169.254.169.254"} {
		if !blockedAddr(net.ParseIP(s)) {
			t.Errorf("%s should be blocked for page fetches", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "2606:4700::1111"} {
		if blockedAddr(net.ParseIP(s)) {
			t.Errorf("%s should be allowed", s)
		}
	}
}

func TestLocalHTTPClientRefusesPublicAndRedirects(t *testing.T) {
	// Redirects are never followed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/", http.StatusFound)
	}))
	defer srv.Close()
	resp, err := localHTTPClient.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("redirect was followed or hidden: %d", resp.StatusCode)
	}
	// A public literal address is refused at connect time.
	if _, err := localHTTPClient.Get("http://8.8.8.8/"); err == nil {
		t.Fatal("public address must be refused")
	}
}
