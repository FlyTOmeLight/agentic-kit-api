// browser-egress-proxy is the public-address gate for an isolated egress Pod.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/browserproxy"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

func proxyOptions(flags *flag.FlagSet, args []string, user, password string) (browserproxy.Options, error) {
	address := flags.String("listen", "127.0.0.1:8080", "proxy listen address")
	allowHTTP := flags.Bool("allow-http", false, "permit validated HTTP requests")
	withoutAuth := flags.Bool("without-auth", false, "disable proxy authentication")
	maxTimeoutSec := flags.Int("max-timeout-sec", 120, "maximum browser action timeout in seconds (1–120)")
	if err := flags.Parse(args); err != nil {
		return browserproxy.Options{}, err
	}
	if *maxTimeoutSec < 1 || *maxTimeoutSec > 120 {
		return browserproxy.Options{}, errors.New("max-timeout-sec must be between 1 and 120")
	}
	if !*withoutAuth && (user == "" || password == "") {
		return browserproxy.Options{}, errors.New(
			"BROWSER_PROXY_USERNAME and BROWSER_PROXY_PASSWORD are required",
		)
	}
	return browserproxy.Options{
		Address: *address, Policy: browserpolicy.Policy{AllowHTTP: *allowHTTP, MaxTimeoutSec: *maxTimeoutSec},
		RequireAuth: !*withoutAuth, Username: user, Password: password,
	}, nil
}

func main() {
	options, err := proxyOptions(
		flag.CommandLine, os.Args[1:], os.Getenv("BROWSER_PROXY_USERNAME"), os.Getenv("BROWSER_PROXY_PASSWORD"),
	)
	if err != nil {
		log.Fatal(err)
	}
	proxy, err := browserproxy.Start(options)
	if err != nil {
		log.Fatal(err)
	}
	defer proxy.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
}
