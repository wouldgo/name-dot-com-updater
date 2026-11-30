package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/wouldgo/name-dot-com-updater/pkg"
	"github.com/wouldgo/name-dot-com-updater/pkg/opts"
	publicip "github.com/wouldgo/name-dot-com-updater/pkg/public_ip"
	"go.uber.org/zap"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// main exits through log.Fatal before options exist, since the zap logger is built from them.
	options, err := opts.LoadOptions()
	if err != nil {
		log.Fatal(err)
	}
	logger := options.Logger()

	// main only warns on a failed lookup: Reconcile fails at the first A or AAAA record that needs the missing address.
	var addrs pkg.Addresses
	lookup := publicip.PublicIP{}
	addrs.IPv4, addrs.IPv4Err = lookup.Get(ctx, logger)
	if addrs.IPv4Err != nil {
		logger.Warn("public ipv4 unavailable", zap.Error(addrs.IPv4Err))
	}
	addrs.IPv6, addrs.IPv6Err = lookup.GetIPv6(ctx, logger)
	if addrs.IPv6Err != nil {
		logger.Warn("public ipv6 unavailable", zap.Error(addrs.IPv6Err))
	}

	if err := options.API().Reconcile(ctx, logger, options.Domains, addrs); err != nil {
		logger.Fatal("reconciling records", zap.Error(err))
	}
}
