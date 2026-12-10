// Package hostpattern matches request hosts against trusted host patterns, so
// TrustHosts and the Inertia DevTools recorder read one grammar.
package hostpattern

import "strings"

// Match reports whether host matches pattern, ignoring case: "example.com"
// matches that exact host, "*.example.com" matches any subdomain but not
// example.com itself, and "*" matches every host.
func Match(pattern, host string) bool {
	if parent, ok := strings.CutPrefix(pattern, "*."); ok {
		return Subdomain(host, parent)
	}

	return pattern == "*" || strings.EqualFold(pattern, host)
}

// Subdomain reports whether host is a subdomain of parent, ignoring case.
func Subdomain(host, parent string) bool {
	if len(host) <= len(parent)+1 || parent == "" {
		return false
	}
	suffix := host[len(host)-len(parent)-1:]

	return suffix[0] == '.' && strings.EqualFold(suffix[1:], parent)
}
