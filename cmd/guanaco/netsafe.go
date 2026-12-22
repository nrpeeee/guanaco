package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Whether an endpoint counts as "local" decides where private data may go
// (document excerpts, tool output), so it is derived from the endpoint's
// network destination and never taken from client-supplied metadata.

func addrIsLocal(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast()
}

type hostLocalEntry struct {
	local bool
	until time.Time
}

var (
	hostLocalCache  sync.Map // lower-cased host -> hostLocalEntry
	hostLocalStores atomic.Uint64
)

const (
	hostLocalTTL       = 30 * time.Second
	hostLookupBudget   = 2 * time.Second
	hostLocalMaxSize   = 1024
	hostLocalSweepMask = 63 // sweep expired entries every 64 stores
)

func pruneHostLocalCache(now time.Time) {
	n := 0
	hostLocalCache.Range(func(k, v any) bool {
		if !now.Before(v.(hostLocalEntry).until) {
			hostLocalCache.Delete(k)
		} else {
			n++
		}
		return true
	})
	if n > hostLocalMaxSize {
		hostLocalCache.Clear()
	}
}

// hostIsLocal reports whether host is a loopback, link-local or RFC 1918
// private address, or a name whose every resolved address is one. Names that
// do not resolve are not local.
func hostIsLocal(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	if a, err := netip.ParseAddr(host); err == nil {
		return addrIsLocal(a)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	now := time.Now()
	if v, ok := hostLocalCache.Load(host); ok {
		if e := v.(hostLocalEntry); now.Before(e.until) {
			return e.local
		}
		hostLocalCache.Delete(host)
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostLookupBudget)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	local := err == nil && len(addrs) > 0
	for _, a := range addrs {
		if !addrIsLocal(a) {
			local = false
		}
	}
	now = time.Now()
	hostLocalCache.Store(host, hostLocalEntry{local, now.Add(hostLocalTTL)})
	if hostLocalStores.Add(1)&hostLocalSweepMask == 0 {
		pruneHostLocalCache(now)
	}
	return local
}

// baseIsLocal applies hostIsLocal to the host of a base URL.
func baseIsLocal(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	return hostIsLocal(u.Hostname())
}

// Outbound HTTP clients that enforce their network boundary at connect time.
//
// Checking a URL's DNS answer first and then letting a normal client connect
// is a race: the name can resolve to something else the second time (DNS
// rebinding), and an HTTP(S)_PROXY setting makes the dialer see only the proxy.
// So the clients below have no proxy and test the address that is really being
// connected to, in net.Dialer.Control, which runs after resolution.
//
//	pageClient       public addresses only  (web pages found by a search)
//	localHTTPClient  this machine / LAN only (speech-to-text, llama-server management)
//	localAPIClient   this machine / LAN only (chat and embeddings on local providers)
//	ollamaClient     this machine / LAN only, unless -ollama names a remote host

var (
	cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)} // carrier-grade NAT, Tailscale
	// Deprecated IPv6 site-local space, and the NAT64 prefixes, which translate
	// to IPv4 and so can reach internal IPv4 hosts on a dual-stack network.
	siteLocal6 = &net.IPNet{IP: net.ParseIP("fec0::"), Mask: net.CIDRMask(10, 128)}
	nat64      = &net.IPNet{IP: net.ParseIP("64:ff9b::"), Mask: net.CIDRMask(96, 128)}
	nat64Local = &net.IPNet{IP: net.ParseIP("64:ff9b:1::"), Mask: net.CIDRMask(48, 128)}
)

func blockedAddr(ip net.IP) bool {
	return ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() || cgnat.Contains(ip) ||
		siteLocal6.Contains(ip) || nat64.Contains(ip) || nat64Local.Contains(ip)
}

func privateIP(ip net.IP) bool {
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// dialControl returns a Dialer.Control hook that lets a connection through only
// if ok accepts the resolved address.
func dialControl(ok func(net.IP) bool, refusal string) func(network, address string, _ syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		host, _, _ = strings.Cut(host, "%") // a link-local address may carry a zone: fe80::1%eth0
		if !ok(net.ParseIP(host)) {
			return errors.New(refusal)
		}
		return nil
	}
}

func safeTransport(ok func(net.IP) bool, refusal string, dialTimeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy: nil, // behind a proxy the dialer would only ever see the proxy
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
			Control:   dialControl(ok, refusal),
		}).DialContext,
		TLSHandshakeTimeout: dialTimeout,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConnsPerHost: 8,
	}
}

// sameHostRedirect follows a redirect only to the same host and port, so a
// server can't send a request (or the private text in it) on to another
// machine or to another service on this one.
func sameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if from := via[0].URL; req.URL.Scheme != from.Scheme || !strings.EqualFold(req.URL.Host, from.Host) {
		return fmt.Errorf("the server redirected to another address (%s://%s); check the configured URL", req.URL.Scheme, req.URL.Host)
	}
	return nil
}

// pageClient refuses loopback, private and other internal addresses so a
// search result can't be used to poke at your LAN or local services (SSRF).
var pageClient = &http.Client{
	Timeout:   8 * time.Second,
	Transport: safeTransport(func(ip net.IP) bool { return !blockedAddr(ip) }, "blocked non-public address", 5*time.Second),
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 4 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// localHTTPClient only ever connects to loopback, link-local or private
// addresses, so audio can't leave the local network even if a hostname is
// rebound after it was validated. No overall timeout: callers pass a context.
var localHTTPClient = &http.Client{
	Transport: safeTransport(privateIP, "this server must be on this computer or your local network", 5*time.Second),
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // a redirect is never followed off the validated URL
	},
}

// localAPIClient is for model servers on this machine or the LAN (llama.cpp,
// LM Studio, …). Prompts sent there can hold document excerpts and tool output.
// Like Ollama's client it has no response-header timeout: such a server answers
// only once it has loaded the model and read the prompt, and a 20 GB model
// partly in system RAM can take minutes to get there. A stalled server is still
// cut off by the user's Stop (the request context). Redirects are refused as in
// cloudClient, since a local endpoint may carry a key too.
var localAPIClient = &http.Client{
	Transport: safeTransport(privateIP, "local provider must resolve to this machine or your local network", 10*time.Second),
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// ollamaClient has no overall timeout (responses stream for minutes), but a
// dial timeout so a wrong -ollama host fails in seconds instead of hanging on
// the OS default.
var ollamaClient = &http.Client{
	Transport: ollamaTransport{
		local: safeTransport(privateIP, "Ollama's address no longer points to this machine or your local network", 10*time.Second),
		remote: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     90 * time.Second,
			MaxIdleConnsPerHost: 8,
		},
	},
	CheckRedirect: sameHostRedirect,
}

// ollamaTransport keeps a local Ollama local. A remote one is allowed too, but
// only by naming it with -ollama or OLLAMA_HOST when Guanaco is started.
type ollamaTransport struct{ local, remote http.RoundTripper }

func (t ollamaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if hostIsLocal(r.URL.Hostname()) {
		return t.local.RoundTrip(r)
	}
	return t.remote.RoundTrip(r)
}
