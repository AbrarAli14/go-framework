package web

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// Proxies holds the set of reverse proxies trusted to supply client IP
// addresses, schemes, and hosts via X-Forwarded-* headers. The zero value
// trusts no proxies and strips forwarded headers from every incoming request.
type Proxies struct {
	all      bool
	networks []netip.Prefix
}

// ParseProxies parses IP addresses and CIDR networks (such as "10.0.0.0/8")
// into a [Proxies] trust list. Passing "*" trusts whichever proxy calls the
// application, for when you don't know your load balancer's address. It
// returns an error if any entry is not a valid IP address, CIDR prefix, or
// "*".
func ParseProxies(proxies ...string) (Proxies, error) {
	var trusted Proxies
	for _, proxy := range proxies {
		proxy = strings.TrimSpace(proxy)
		if proxy == "*" {
			return Proxies{all: true}, nil
		}

		network, err := netip.ParsePrefix(proxy)
		if err != nil {
			address, addressErr := netip.ParseAddr(proxy)
			if addressErr != nil {
				return Proxies{}, fmt.Errorf("web: %q isn't an IP address or network, such as 10.0.0.0/8", proxy)
			}
			network = netip.PrefixFrom(address, address.BitLen())
		}
		trusted.networks = append(trusted.networks, network.Masked())
	}

	return trusted, nil
}

func (p Proxies) trusts(address netip.Addr) bool {
	if p.all {
		return true
	}
	for _, network := range p.networks {
		if network.Contains(address) {
			return true
		}
	}

	return false
}

var forwardedHeaders = []string{
	"Forwarded",
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Port",
	"X-Forwarded-Prefix",
	"X-Forwarded-Proto",
}

// apply works out the visitor's address and scheme, and the request's host.
// Forwarded headers from a peer that isn't a trusted proxy are removed, so
// nothing later can believe them by mistake.
func (p Proxies) apply(hr *http.Request) (ip string, secure bool) {
	peer, isAddress := peerAddress(hr.RemoteAddr)
	ip, secure = hr.RemoteAddr, hr.TLS != nil
	if isAddress {
		ip = peer.String()
	}

	if !isAddress || !p.trusts(peer) {
		for _, name := range forwardedHeaders {
			delete(hr.Header, name)
		}
	} else {
		if client, ok := p.client(hr.Header.Values("X-Forwarded-For"), peer); ok {
			ip = client.String()
		}
		if scheme := firstForwarded(hr.Header, "X-Forwarded-Proto"); strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https") {
			secure = strings.EqualFold(scheme, "https")
		}
		if host := firstForwarded(hr.Header, "X-Forwarded-Host"); isValidHost(host) {
			hr.Host = host
		}
	}

	// A host such as example.com:@evil.com would pass for example.com in a
	// host check while every URL built from it pointed at evil.com.
	if !isValidHost(hr.Host) {
		hr.Host = "localhost"
	}

	return ip, secure
}

// client returns the visitor's address from the X-Forwarded-For chain: the
// last address that isn't a trusted proxy, or the first when all are. With
// "*", only the calling proxy is trusted: the addresses before it may be
// whatever the visitor sent.
func (p Proxies) client(values []string, peer netip.Addr) (netip.Addr, bool) {
	var chain []netip.Addr
	for _, value := range values {
		for entry := range strings.SplitSeq(value, ",") {
			if address, ok := peerAddress(strings.TrimSpace(entry)); ok {
				chain = append(chain, address)
			}
		}
	}
	if len(chain) == 0 {
		return netip.Addr{}, false
	}

	for i := len(chain) - 1; i >= 0; i-- {
		proxy := p.trusts(chain[i])
		if p.all {
			proxy = chain[i] == peer
		}
		if !proxy {
			return chain[i], true
		}
	}

	return chain[0], true
}

// peerAddress parses an address that may carry a port or brackets.
func peerAddress(text string) (netip.Addr, bool) {
	if address, err := netip.ParseAddr(text); err == nil {
		return address.Unmap(), true
	}
	if address, err := netip.ParseAddrPort(text); err == nil {
		return address.Addr().Unmap(), true
	}
	if host, _, err := net.SplitHostPort(text); err == nil {
		text = host
	}
	address, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(text, "["), "]"))

	return address.Unmap(), err == nil
}

// firstForwarded returns a forwarded header's first value. Behind a chain
// of proxies each hop adds one, and the first is what the visitor used.
func firstForwarded(header http.Header, name string) string {
	first, _, _ := strings.Cut(header.Get(name), ",")

	return strings.TrimSpace(first)
}

func isValidHost(value string) bool {
	if value == "" {
		return false
	}

	host, port := value, ""
	if rest, bracketed := strings.CutPrefix(value, "["); bracketed {
		address, after, closed := strings.Cut(rest, "]")
		if _, err := netip.ParseAddr(address); err != nil || !closed {
			return false
		}
		host, port = "", after
	} else if colon := strings.LastIndexByte(value, ':'); colon >= 0 {
		host, port = value[:colon], value[colon:]
		if host == "" {
			return false
		}
	}

	for _, char := range []byte(host) {
		if !isAlphanumeric(char) && !strings.ContainsRune("-._", rune(char)) {
			return false
		}
	}
	if port == "" {
		return true
	}

	digits, colon := strings.CutPrefix(port, ":")

	return colon && len(digits) >= 1 && len(digits) <= 5 && strings.Trim(digits, "0123456789") == ""
}
