package middleware

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ClientIPLogAttrs returns the source addresses to record for a request.
//
// client_ip is the address that connected to the load balancer, or directly to
// this server. The load balancer appends it as the last X-Forwarded-For entry,
// so that entry is used only when the peer is on a private network.
//
// reported_client_ip is the address an earlier proxy, such as Netlify, reported
// for its own client. Callers can forge it, so never use it for access control.
func ClientIPLogAttrs(r *http.Request) []slog.Attr {
	client := parseIP(r.RemoteAddr)
	var reported netip.Addr
	if client.IsPrivate() || client.IsLoopback() {
		forwarded := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if last := parseIP(forwarded[len(forwarded)-1]); last.IsValid() {
			client = last
			if len(forwarded) > 1 {
				reported = parseIP(forwarded[len(forwarded)-2])
			}
		}
		if netlify := parseIP(r.Header.Get("X-Nf-Client-Connection-Ip")); netlify.IsValid() {
			reported = netlify
		}
	}

	var attrs []slog.Attr
	if client.IsValid() {
		attrs = append(attrs, slog.String("client_ip", client.String()))
	}
	if reported.IsValid() && reported != client {
		attrs = append(attrs, slog.String("reported_client_ip", reported.String()))
	}
	return attrs
}

// parseIP accepts an address with or without a port and returns the zero Addr
// for anything else, so caller-supplied text never reaches the logs.
func parseIP(value string) netip.Addr {
	value = strings.TrimSpace(value)
	if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	addr, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap().WithZone("")
}
