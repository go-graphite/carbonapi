package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-graphite/carbonapi/promapi"
	"github.com/lomik/zapwriter"
)

var BuildVersion = "development"

func main() {
	config := flag.String("config", "", "Prometheus reader YAML configuration")
	backend := flag.String("inproc-backend", "", "Sealed go-carbon TOML configuration")
	version := flag.Bool("version", false, "Print version")
	flag.Parse()
	if *version {
		fmt.Println(BuildVersion)
		return
	}
	if *config == "" || *backend == "" {
		flag.Usage()
		os.Exit(2)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *config, *backend); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, config, backend string) error {
	cfg, err := loadConfig(config)
	if err != nil {
		return err
	}
	app, err := sealedBackend(backend)
	if err != nil {
		return err
	}
	opts := cfg.Prometheus
	if err := zapwriter.ApplyConfig(app.Config.Logging); err != nil {
		return err
	}
	if err := app.Start(); err != nil {
		return err
	}
	drained := true
	defer func() {
		if drained {
			app.Stop()
		}
	}()
	if ctx.Err() != nil {
		return nil
	}

	wire := &http.Transport{MaxIdleConnsPerHost: 10, IdleConnTimeout: 90 * time.Second}
	defer wire.CloseIdleConnections()
	storageURL := "http://" + app.Carbonserver.HTTPListener().Addr().String()
	transport := localSelectTransport{selectRows: app.Carbonserver.SelectInProcess, wire: wire}
	api, err := promapi.NewWithBackendTransport(storageURL, transport, opts.AllowedTenants, opts.SplitQueriesByInterval, opts.DiscoveryOptions, opts.QueryLimits, opts.FrontendOptions)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen for Prometheus requests: %w", err)
	}
	server := &http.Server{Handler: readerHandler(api, cfg.Prefix), ReadHeaderTimeout: 10 * time.Second}
	errs := make(chan error, 1)
	go func() { errs <- server.Serve(listener) }()
	select {
	case err = <-errs:
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if stopErr := server.Shutdown(shutdown); stopErr != nil {
		// In-process handlers can still hold the inventory. Process exit
		// releases it if the frontend cannot drain within the timeout.
		drained = false
		return errors.Join(err, stopErr, server.Close())
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
