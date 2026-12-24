package api

import (
	"log/slog"
	"net"
	"net/http"
	"strings"
)

// trustedProxies are the reverse proxies whose X-Forwarded-For is believed.
type trustedProxies []*net.IPNet

// parseTrustedProxies reads IPs and CIDRs, skipping invalid entries.
func parseTrustedProxies(entries []string) trustedProxies {
	var nets trustedProxies
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		cidr := entry
		if ip := net.ParseIP(entry); ip != nil {
			cidr += "/128"
			if ip.To4() != nil {
				cidr = entry + "/32"
			}
		}
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			slog.Warn("ignoring invalid GAMARR_TRUSTED_PROXIES entry", "entry", sanitizeLog(entry))
			continue
		}
		nets = append(nets, n)
	}
	return nets
}

// clientAddr is the address a request is counted against for throttling.
// X-Forwarded-For is honored only from a configured reverse proxy; from anyone
// else it is attacker-controlled and would hand out a fresh budget per request.
// The port is dropped, or every new connection would get one too.
func (p trustedProxies) clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil {
		for _, n := range p {
			if n.Contains(ip) {
				if last := lastForwardedFor(r); last != "" {
					return last
				}
			}
		}
	}
	return host
}

// lastForwardedFor returns the entry the nearest proxy added. Some proxies add
// their own header line instead of extending the client's, so all lines count.
func lastForwardedFor(r *http.Request) string {
	parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	return strings.TrimSpace(parts[len(parts)-1])
}
