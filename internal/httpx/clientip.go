// Package httpx has the HTTP helpers that more than one package needs. It imports
// none of the others.
package httpx

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// ParseTrustedProxies checks the setting server.trusted_proxies and returns it as
// ranges for ClientIP. An entry is an address or a range, or several of them with
// commas or spaces between, as an environment variable has them.
func ParseTrustedProxies(entries []string) ([]string, error) {
	var ranges []string
	for _, entry := range entries {
		for _, s := range strings.FieldsFunc(entry, func(r rune) bool { return r == ',' || r == ' ' }) {
			prefix, err := parseRange(s)
			if err != nil {
				return nil, fmt.Errorf("%q %w", s, err)
			}
			ranges = append(ranges, prefix.String())
		}
	}
	return ranges, nil
}

func parseRange(s string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(s)
	if err != nil {
		addr, err := netip.ParseAddr(s)
		if err != nil || addr.Zone() != "" {
			return prefix, errors.New("is not an IP address or a range such as 10.0.0.0/8")
		}
		prefix = netip.PrefixFrom(addr, addr.BitLen())
	}
	// Addresses are compared in their IPv4 form, which an IPv6 range never contains
	if prefix.Addr().Is4In6() {
		if prefix.Bits() < 96 {
			return prefix, errors.New("is neither an IPv4 range nor an IPv6 range")
		}
		prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
	}
	if prefix.Bits() == 0 {
		return prefix, errors.New("contains every address, so any client could pass for another")
	}
	return prefix.Masked(), nil
}

// ClientIP finds out the address of the client, for RequestIP and ClientKey. That
// is who opened the connection, unless it is in one of the trusted ranges. Then it
// is the last address in X-Forwarded-For that is not, because each proxy appends
// the one it was called from, and a client can write anything before that. No
// other header is read. It panics if ParseTrustedProxies does not accept trusted.
//
// Whoever is in a trusted range can pass for any address: theirs is skipped, and
// what they wrote before it counts. So the ranges must hold nothing but proxies.
func ClientIP(trusted []string) func(http.Handler) http.Handler {
	ranges, err := ParseTrustedProxies(trusted)
	if err != nil {
		panic("httpx.ClientIP: " + err.Error())
	}
	if len(ranges) == 0 {
		return middleware.ClientIPFromRemoteAddr
	}
	return middleware.ClientIPFromXFF(ranges...)
}

// RequestIP returns the address of the client, or "" if it is not known: a trusted
// proxy did not name it, or ClientIP did not run.
func RequestIP(r *http.Request) string {
	return middleware.GetClientIP(r.Context())
}

// ClientKey identifies the client for a rate limit. It is never empty. Clients
// that are not known share the key of the proxy they came through.
func ClientKey(r *http.Request) string {
	if addr := middleware.GetClientIPAddr(r.Context()); addr.IsValid() {
		return network(addr)
	}
	if peer, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return "unknown@" + network(peer.Addr().Unmap())
	}
	return "unknown"
}

// network returns an IPv4 address as it is, and of an IPv6 address the /64, since
// that is the least that one customer gets.
func network(addr netip.Addr) string {
	if addr.Is4() {
		return addr.String()
	}
	prefix, _ := addr.WithZone("").Prefix(64) // cannot fail for IPv6
	return prefix.String()
}

// WarnProxies logs when requests show that server.trusted_proxies does not fit the
// proxies in use, each problem at most once an hour. It goes after ClientIP and
// takes the same ranges.
func WarnProxies(trusted []string, log *zap.Logger) func(http.Handler) http.Handler {
	log = log.WithOptions(zap.WrapCore(func(core zapcore.Core) zapcore.Core {
		return zapcore.NewSamplerWithOptions(core, time.Hour, 1, 0)
	}))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			peer, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				peer = r.RemoteAddr
			}
			ip := RequestIP(r)
			addr, _ := netip.ParseAddr(peer)
			direct := ip != "" && ip == addr.Unmap().String()
			switch {
			case direct && forwarded(r):
				log.Warn("ignored a forwarding header, because the address it came from is not in "+
					"server.trusted_proxies (ARGUS_SERVER_TRUSTED_PROXIES). If that is your proxy, add it: "+
					"until then all its users count as one client and share one rate limit",
					zap.String("address", peer), zap.Strings("trusted_proxies", trusted))
			case ip == "" && r.Method != http.MethodGet && r.Method != http.MethodHead: // health checks have no client
				log.Warn("cannot tell which client a request is from, so it shares one rate limit with others "+
					"like it. server.trusted_proxies must hold only proxies, not clients, and each proxy must "+
					"append the address it is called from, without a port, to X-Forwarded-For",
					zap.String("address", peer))
			}
			next.ServeHTTP(w, r)
		})
	}
}

func forwarded(r *http.Request) bool {
	for _, name := range []string{"X-Forwarded-For", "X-Real-Ip", "Forwarded"} {
		if len(r.Header[name]) > 0 {
			return true
		}
	}
	return false
}

// BroadRanges returns those of the ranges, as ParseTrustedProxies returns them, that
// are so large that they probably hold more than proxies: an IPv4 /16 or an IPv6
// /48, and anything above.
func BroadRanges(ranges []string) []string {
	var broad []string
	for _, r := range ranges {
		prefix, err := netip.ParsePrefix(r)
		if err == nil && (prefix.Bits() <= 16 || (prefix.Addr().Is6() && prefix.Bits() <= 48)) {
			broad = append(broad, r)
		}
	}
	return broad
}
