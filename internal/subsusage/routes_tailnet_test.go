package subsusage

import (
	"context"
	"net"
	"net/http"
	"testing"
)

func TestViaTailnetNeedsLocalTailnetAddress(t *testing.T) {
	req := func(local string) *http.Request {
		r, _ := http.NewRequest("GET", "http://aurora-s1:8317/usage/", nil)
		if local == "" {
			return r
		}
		addr, _ := net.ResolveTCPAddr("tcp", local)
		return r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, addr))
	}
	peer := net.ParseIP("100.75.209.9")
	if !viaTailnet(req("100.70.40.95:8317"), peer) {
		t.Fatal("peer reaching the tailnet address should pass")
	}
	if viaTailnet(req("192.168.15.21:8317"), peer) {
		t.Fatal("100.64/10 client on a non-tailnet address (ISP CGNAT) should not pass")
	}
	if viaTailnet(req(""), peer) || viaTailnet(req("100.70.40.95:8317"), net.ParseIP("8.8.8.8")) {
		t.Fatal("missing local address or public client should not pass")
	}
	for host, want := range map[string]bool{"100.70.40.95:8317": true, "aurora-s1.tail396b86.ts.net": true, "100.128.0.1": false, "evil.com": false} {
		if got := hostAllowed(host); got != want {
			t.Errorf("hostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}
