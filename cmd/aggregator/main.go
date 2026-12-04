// Command aggregator serves GET /v1/offers/{sku}/best: it asks every
// configured supplier for the SKU in parallel and returns the cheapest offer
// in stock among those that answered within the request budget.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Uki7991/price-aggregator/internal/aggregator"
	"github.com/Uki7991/price-aggregator/internal/config"
	"github.com/Uki7991/price-aggregator/internal/httpapi"
	"github.com/Uki7991/price-aggregator/internal/reqid"
	"github.com/Uki7991/price-aggregator/internal/supplier"
)

func main() {
	if err := run(); err != nil {
		slog.Error("aggregator stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// reqid.Handler adds request_id to every record logged with a request's
	// context, so call sites do not have to.
	logger := slog.New(reqid.Handler{Handler: slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel})})
	slog.SetDefault(logger)

	// ctx is cancelled on Ctrl+C or SIGTERM (what Kubernetes sends on rollout).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Keep enough idle connections for a full set of in-flight requests.
	hc := supplier.NewHTTPClient(cfg.SupplierTimeout, max(64, cfg.SupplierMaxInFlight))
	suppliers := make([]aggregator.Supplier, 0, len(cfg.Suppliers))
	for _, s := range cfg.Suppliers {
		suppliers = append(suppliers, supplier.NewClient(supplier.Config{
			Name:        s.Name,
			BaseURL:     s.URL,
			Currency:    cfg.Currency,
			MaxInFlight: cfg.SupplierMaxInFlight,
		}, hc))
	}
	agg, err := aggregator.New(suppliers, aggregator.Options{
		Budget:          cfg.RequestBudget,
		CacheTTL:        cfg.CacheTTL,
		PartialCacheTTL: cfg.PartialCacheTTL,
		CacheMaxEntries: cfg.CacheMaxEntries,
		Logger:          logger,
	})
	if err != nil {
		return err
	}
	api := httpapi.New(agg, logger)

	// http.ListenAndServe has no timeouts at all; a production server needs them.
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	if cfg.DebugAddr != "" {
		dbg := &http.Server{Addr: cfg.DebugAddr, Handler: debugMux(), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			logger.Info("debug server listening", "addr", cfg.DebugAddr)
			if err := dbg.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("debug server", "err", err)
			}
		}()
		defer func() { _ = dbg.Close() }()
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.Addr, "suppliers", len(suppliers))
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		return fmt.Errorf("listen: %w", err) // e.g. the port is taken
	case <-ctx.Done():
	}
	stop() // a second Ctrl+C now kills the process instead of waiting

	// Graceful shutdown: report not ready, give the load balancer time to
	// notice, then stop accepting connections and wait for running requests.
	logger.Info("shutting down", "drain_delay", cfg.DrainDelay)
	api.SetReady(false)
	time.Sleep(cfg.DrainDelay)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("listen: %w", err)
	}
	logger.Info("stopped")
	return nil
}

// debugMux serves pprof on a separate, internal-only listener.
func debugMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}
