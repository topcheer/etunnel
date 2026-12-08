// Command etunnel exposes a local port through an etunnel server.
//
//	etunnel -s wss://t.example.com/tunnel 8080
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	etunnel "github.com/topcheer/etunnel/sdk"
)

// version is injected at build time (-ldflags "-X main.version=$(cat VERSION)");
// "dev" marks a plain `go build` without the release pipeline.
var version = "dev"

func main() {
	var (
		server    = flag.String("server", os.Getenv("ETUNNEL_SERVER"), "tunnel server, e.g. wss://t.example.com/tunnel")
		local     = flag.String("local", "", "local address to expose (default: 127.0.0.1:<port arg>)")
		subdomain = flag.String("subdomain", "", "request a static subdomain (free key: 1, paid: more)")
		token     = flag.String("token", os.Getenv("ETUNNEL_TOKEN"), "API key (free key gets 1 static subdomain)")
		reconnect = flag.Bool("reconnect", os.Getenv("ETUNNEL_RECONNECT") != "0", "reconnect automatically when the connection drops")
		routes    = multiFlag{}
	)
	flag.Var(&routes, "route", "multi-target route PREFIX=ADDR[,strip] (repeatable, e.g. -route /api=127.0.0.1:8080,strip -route /=:3000); replaces -local")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: etunnel [-server URL] [-token KEY] [-subdomain NAME] <local-port-or-addr>\n"+
			"       etunnel [-server URL] -route PREFIX=ADDR[,strip]... \n\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() < 1 && *local == "" && len(routes.list) == 0 {
		flag.Usage()
		os.Exit(2)
	}
	routeOpts, err := parseRoutes(routes.list)
	if err != nil {
		fmt.Fprintln(os.Stderr, "etunnel: "+err.Error())
		os.Exit(2)
	}
	if len(routeOpts) > 0 && *local != "" {
		fmt.Fprintln(os.Stderr, "etunnel: -route and -local are mutually exclusive")
		os.Exit(2)
	}
	if len(routeOpts) > 0 && flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "etunnel: positional <local-port-or-addr> cannot be combined with -route")
		os.Exit(2)
	}
	if *local == "" {
		arg := flag.Arg(0)
		*local = arg
		if len(arg) > 0 && arg[0] == ':' {
			*local = "127.0.0.1" + arg
		} else if allDigits(arg) {
			*local = "127.0.0.1:" + arg
		}
	}
	if *server == "" {
		fmt.Fprintln(os.Stderr, "etunnel: -server (or ETUNNEL_SERVER) is required")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := etunnel.Options{
		Server:    *server,
		LocalAddr: *local,
		Routes:    routeOpts,
		Subdomain: *subdomain,
		Token:     *token,
		Client:    "etunnel-cli/" + version,
		OnLog: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "etunnel: "+format+"\n", args...)
		},
		OnReconnect: func(attempt int, url string) {
			fmt.Fprintf(os.Stderr, "\n\x1b[32m\u2713 reconnected after %d attempt(s)\x1b[0m\n\x1b[1m  same URL: %s\x1b[0m\n\n", attempt, url)
		},
	}
	// Auto-reconnect by default: a dropped connection (network blip, server
	// deploy) is re-dialled with backoff, and the resume token keeps the same
	// public URL. -reconnect=false restores the one-shot behaviour.
	var t *etunnel.Tunnel
	if *reconnect {
		rt, rerr := etunnel.ConnectReconnecting(ctx, opts)
		if rerr != nil {
			fmt.Fprintln(os.Stderr, "etunnel:", rerr)
			os.Exit(1)
		}
		defer rt.Close("client closed")
		fmt.Printf("\n  %s  ->  http://%s\n", rt.URL(), *local)
		fmt.Print(promoLines())
		<-rt.Done()
		fmt.Fprintln(os.Stderr, "\netunnel: closed")
		return
	}
	t, err = etunnel.Connect(ctx, opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "etunnel:", err)
		os.Exit(1)
	}

	fmt.Printf("\n  %s  ->  http://%s\n", t.URL(), *local)
	if !t.ExpiresAt().IsZero() {
		fmt.Printf("  plan: %s, expires: %s\n", t.Plan(), t.ExpiresAt().Format(time.RFC3339))
	}
	fmt.Print(promoLines())

	<-t.Done()
	fmt.Fprintln(os.Stderr, "\netunnel: closed:", t.CloseReason())
}

// promoLines is the sign-off printed under the public URL: where to star
// the project, and the agent it is built with. Plain lines, after the URL
// line, so terminals turn them into clickable links and scripts that scan
// the output for the URL are unaffected.
func promoLines() string {
	return "  \u2605 etunnel on GitHub: https://github.com/topcheer/etunnel\n" +
		"    built with ggcode:  https://github.com/topcheer/ggcode\n\n"
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
