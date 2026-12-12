package server

import (
	"fmt"
	"strings"
)

// Names nobody can register as a custom subdomain.
//
// A tunnel answers at https://<name>.<domain>, so a name that reads like the
// service itself - www, login, billing, support - or like mail, DNS or a
// payment company would lead the service's own visitors to a customer's
// page under the service's domain. Those names are kept:
//
//   - POST /api/me/domain (and the /me page that shares it) answers
//     403 subdomain_reserved;
//   - both availability checks (/me/domain-check, the partner API in
//     docs/partner-burrow.md) answer "reserved", and suggestions never
//     offer such a name;
//   - a kept short name was never for sale: it is left out of the stock of
//     its length (short_domain_stock.go).
//
// Keeping a name takes nothing away from anyone. An account that registered
// a name before it was kept keeps it, and a purchase that already holds one
// can still be restored and renewed until it expires. Random subdomains are
// word-word-xxxxx and never match.

// reservedSubdomains are kept by their exact name. A trailing run of digits
// does not free a name (www2, api3, login2024).
var reservedSubdomains = map[string]bool{
	// Reads like the service itself.
	"admin": true, "administrator": true, "api": true, "app": true, "apps": true,
	"account": true, "accounts": true, "auth": true, "sso": true,
	"login": true, "log-in": true, "signin": true, "sign-in": true, "signup": true, "sign-up": true,
	"billing": true, "checkout": true, "invoice": true, "invoices": true,
	"pay": true, "payment": true, "payments": true, "pricing": true, "purchase": true,
	"secure": true, "security": true, "ssl": true, "tls": true,
	"portal": true, "dashboard": true, "console": true, "status": true,
	"support": true, "help": true, "contact": true,
	"www": true, "tunnel": true, "tunnels": true,
	// What the service's own site would be called.
	"blog": true, "docs": true, "news": true, "forum": true, "community": true, "wiki": true,
	"shop": true, "store": true, "download": true, "downloads": true, "cdn": true,
	"abuse": true, "legal": true, "terms": true, "privacy": true,
	"hostmaster": true, "postmaster": true, "webmaster": true, "no-reply": true, "noreply": true,
	// Mail, DNS and the network.
	"mail": true, "webmail": true, "smtp": true, "imap": true, "pop": true,
	"autoconfig": true, "autodiscover": true, "mx": true,
	"dns": true, "ns": true, "ftp": true, "sftp": true, "ssh": true, "vpn": true,
	"proxy": true, "ws": true, "grpc": true,
	// Companies whose customers could be led here.
	"apple": true, "appleid": true, "icloud": true, "appstore": true, "itunes": true,
	"paypal": true, "stripe": true, "alipay": true, "wechatpay": true,
	// The service's own label: t.t.etun.uk would read like one of its hosts.
	"t": true,
}

// reservedBrands are this developer's products and handles: the name itself,
// or any hyphen-separated part of a name, must not be one of them
// (etunnel-cli, my-burrow-app, ggcode2).
var reservedBrands = map[string]bool{
	"burrow":     true,
	"easytunnel": true,
	"etun":       true,
	"etunnel":    true,
	"ggcode":     true,
	"topcheer":   true,
}

// reservedSubdomain reports whether the service keeps the subdomain s. It
// knows lowercase names only, which is what every caller validates first.
func reservedSubdomain(s string) bool {
	base := strings.TrimRight(s, "0123456789")
	if reservedSubdomains[base] || reservedBrands[base] {
		return true
	}
	for _, part := range strings.Split(base, "-") {
		if reservedBrands[strings.TrimRight(part, "0123456789")] {
			return true
		}
	}
	return false
}

// reservedShortNamesOf[n] lists every kept name of length n for the three
// short lengths (1-3): a kept word of that length, or a shorter one finished
// with digits. Names of 4 characters and more have no stock to leave.
var reservedShortNamesOf = buildReservedShortNames()

func buildReservedShortNames() [4]map[string]struct{} {
	var sets [4]map[string]struct{}
	for n := 1; n <= 3; n++ {
		sets[n] = map[string]struct{}{}
		finish := func(word string) {
			switch pad := n - len(word); {
			case pad == 0:
				sets[n][word] = struct{}{}
			case pad > 0:
				for i := 0; i < pow10[pad]; i++ {
					sets[n][fmt.Sprintf("%s%0*d", word, pad, i)] = struct{}{}
				}
			}
		}
		for word := range reservedSubdomains {
			finish(word)
		}
		for word := range reservedBrands {
			finish(word)
		}
	}
	return sets
}

// pow10 is 10^i for the digit padding above (a name is at most 3 characters
// short of its length here).
var pow10 = [...]int{1, 10, 100}
