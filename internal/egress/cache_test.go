package egress

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/quota"
)

// Spellings of one exit share a transport.
func TestSameExitSharesTransport(t *testing.T) {
	e := &Egress{}
	first, err := e.transport("http://User:Pass@Proxy.Example.COM:8080")
	if err != nil {
		t.Fatal(err)
	}
	for _, spelling := range []string{
		"HTTP://User:Pass@proxy.example.com:8080",
		" http://User:Pass@PROXY.EXAMPLE.COM:8080 ",
	} {
		got, err := e.transport(spelling)
		if err != nil || got != first {
			t.Fatalf("%q: got %p, want %p, err %v", spelling, got, first, err)
		}
	}
	direct, err := e.transport("direct")
	if err != nil {
		t.Fatal(err)
	}
	for _, spelling := range []string{"none", "DIRECT", " None "} {
		got, err := e.transport(spelling)
		if err != nil || got != direct {
			t.Fatalf("%q: got %p, want %p, err %v", spelling, got, direct, err)
		}
	}
	if len(e.transports) != 2 {
		t.Fatalf("transports %d, want 2", len(e.transports))
	}
}

// Addresses that may name different exits or logins keep their own
// transport.
func TestDifferentExitsKeepTheirTransport(t *testing.T) {
	e := &Egress{}
	seen := map[*http.Transport]string{}
	for _, address := range []string{
		"http://user:pass@proxy.example.com:8080",
		"http://User:pass@proxy.example.com:8080",
		"http://user:Pass@proxy.example.com:8080",
		"http://user:pass@proxy.example.com:8081",
		"https://user:pass@proxy.example.com:8080",
		"socks5://user:pass@proxy.example.com:8080",
		"http://user:pass@proxy.example.com:8080/path",
		"http://user:pass@[fe80::1%25ZoneA]:8080",
		"http://user:pass@[fe80::1%25zonea]:8080",
	} {
		transport, err := e.transport(address)
		if err != nil {
			t.Fatal(err)
		}
		if other, ok := seen[transport]; ok {
			t.Fatalf("%q shares the transport of %q", address, other)
		}
		seen[transport] = address
	}
}

// The cache keeps the transports used last.
func TestTransportCacheIsBounded(t *testing.T) {
	e := &Egress{}
	address := func(i int) string { return fmt.Sprintf("http://proxy-%d.example.com:8080", i) }
	kept := map[int]*http.Transport{}
	for i := range maxTransports {
		transport, err := e.transport(address(i))
		if err != nil {
			t.Fatal(err)
		}
		kept[i] = transport
	}
	// Using the first again makes the second the least recently used.
	if _, err := e.transport(address(0)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.transport(address(maxTransports)); err != nil {
		t.Fatal(err)
	}
	if len(e.transports) != maxTransports {
		t.Fatalf("transports %d, want %d", len(e.transports), maxTransports)
	}
	if got, _ := e.transport(address(0)); got != kept[0] {
		t.Fatal("the transport used again was dropped")
	}
	if got, _ := e.transport(address(1)); got == kept[1] {
		t.Fatal("the least recently used transport was kept")
	}
}

// A request in progress ends normally when its transport leaves the cache.
func TestDroppedTransportFinishesItsRequest(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Write([]byte("proxied"))
	}))
	defer proxy.Close()
	e := &Egress{Timeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() {
		resp, err := e.Do(context.Background(), proxy.URL, quota.Request{Method: "GET", URL: "http://upstream.invalid/usage", Header: http.Header{}})
		if err == nil && string(resp.Body) != "proxied" {
			err = fmt.Errorf("body %q", resp.Body)
		}
		done <- err
	}()
	<-entered
	for i := range maxTransports {
		if _, err := e.transport(fmt.Sprintf("http://proxy-%d.example.com:8080", i)); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
