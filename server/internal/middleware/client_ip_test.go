package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIPLogAttrs(t *testing.T) {
	const albPeer = "10.0.1.20:41000"
	tests := []struct {
		name         string
		remoteAddr   string
		forwardedFor []string
		netlifyIP    string
		wantClient   string
		wantReported string
	}{
		{name: "direct public peer", remoteAddr: "203.0.113.9:5000", wantClient: "203.0.113.9"},
		{name: "public peer cannot forge headers", remoteAddr: "203.0.113.9:5000", forwardedFor: []string{"198.51.100.1"}, netlifyIP: "198.51.100.2", wantClient: "203.0.113.9"},
		{name: "in-cluster peer", remoteAddr: albPeer, wantClient: "10.0.1.20"},
		{name: "load balancer client", remoteAddr: albPeer, forwardedFor: []string{"203.0.113.9"}, wantClient: "203.0.113.9"},
		{name: "caller-supplied entry stays unverified", remoteAddr: albPeer, forwardedFor: []string{"192.0.2.1, 198.51.100.1, 203.0.113.9"}, wantClient: "203.0.113.9", wantReported: "198.51.100.1"},
		{name: "repeated header", remoteAddr: albPeer, forwardedFor: []string{"198.51.100.1", "203.0.113.9"}, wantClient: "203.0.113.9", wantReported: "198.51.100.1"},
		{name: "netlify header wins over forwarded entry", remoteAddr: albPeer, forwardedFor: []string{"198.51.100.1, 203.0.113.9"}, netlifyIP: "198.51.100.2", wantClient: "203.0.113.9", wantReported: "198.51.100.2"},
		{name: "same address reported once", remoteAddr: albPeer, forwardedFor: []string{"203.0.113.9"}, netlifyIP: "203.0.113.9", wantClient: "203.0.113.9"},
		{name: "free text is dropped", remoteAddr: albPeer, forwardedFor: []string{"secret-text, 203.0.113.9"}, netlifyIP: "secret-text", wantClient: "203.0.113.9"},
		{name: "invalid last entry falls back to peer", remoteAddr: albPeer, forwardedFor: []string{"198.51.100.1, secret-text"}, wantClient: "10.0.1.20"},
		{name: "ipv6 with port", remoteAddr: albPeer, forwardedFor: []string{"[2001:db8::1]:443"}, wantClient: "2001:db8::1"},
		{name: "zone text is dropped", remoteAddr: albPeer, forwardedFor: []string{"fe80::1%secret-text"}, wantClient: "fe80::1"},
		{name: "invalid peer", remoteAddr: "secret-text"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.RemoteAddr = tt.remoteAddr
			for _, value := range tt.forwardedFor {
				request.Header.Add("X-Forwarded-For", value)
			}
			if tt.netlifyIP != "" {
				request.Header.Set("X-Nf-Client-Connection-Ip", tt.netlifyIP)
			}

			got := map[string]string{}
			for _, attr := range ClientIPLogAttrs(request) {
				got[attr.Key] = attr.Value.String()
			}
			if got["client_ip"] != tt.wantClient || got["reported_client_ip"] != tt.wantReported {
				t.Fatalf("attrs = %v, want client_ip %q and reported_client_ip %q", got, tt.wantClient, tt.wantReported)
			}
		})
	}
}
