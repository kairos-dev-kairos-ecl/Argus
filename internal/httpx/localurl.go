package httpx

import "net"

// LocalURL returns the URL, for this computer, of a server that listens on httpAddr.
func LocalURL(httpAddr string) string {
	host, port, err := net.SplitHostPort(httpAddr)
	if ip := net.ParseIP(host); err == nil && (host == "" || (ip != nil && ip.IsUnspecified())) {
		httpAddr = net.JoinHostPort("localhost", port) // it listens on every address
	}
	return "http://" + httpAddr
}
