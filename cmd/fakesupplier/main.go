// Command fakesupplier stands in for a supplier's API in local runs and demos.
//
// GET /offers/{sku} answers after a random delay. Price and stock come from a
// hash of the supplier name and SKU, so they stay the same between calls;
// some SKUs get a JSON 404 ("no offer") and some calls fail with 500, like a
// real partner.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("fake supplier stopped", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	name := getenv("NAME", "alpha")
	addr := getenv("ADDR", ":9001")
	minLatency := duration("MIN_LATENCY", 20*time.Millisecond)
	maxLatency := max(duration("MAX_LATENCY", 150*time.Millisecond), minLatency)
	errorRate, err := strconv.ParseFloat(getenv("ERROR_RATE", "0.05"), 64)
	if err != nil {
		return errors.New("invalid ERROR_RATE")
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           handler(name, minLatency, maxLatency, errorRate),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("fake supplier listening", "name", name, "addr", addr)
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		return err // e.g. the port is taken
	case <-ctx.Done():
	}

	// Shutdown returns when in-flight requests are done; main must wait for
	// it, or the process exits and cuts them off.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func handler(name string, minLatency, maxLatency time.Duration, errorRate float64) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /offers/{sku}", func(w http.ResponseWriter, r *http.Request) {
		// math/rand is fine here: this is simulated latency, not a secret.
		delay := minLatency + rand.N(maxLatency-minLatency+1) //nolint:gosec // simulated latency
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		if rand.Float64() < errorRate { //nolint:gosec // simulated failures
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		h := fnv.New64a()
		_, _ = h.Write([]byte(name + "/" + r.PathValue("sku")))
		sum := h.Sum64()
		if sum%5 == 0 {
			// The contract: "no offer" is a 404 with a JSON body.
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no offer"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"price":    1000 + sum%9000, // 10.00 to 99.99
			"currency": "USD",
			"stock":    (sum >> 16) % 12, // 0 means out of stock
		})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func duration(key string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(getenv(key, fallback.String()))
	if err != nil || d < 0 {
		return fallback
	}
	return d
}
