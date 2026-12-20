// Command server runs the Go-CloudDrive sync server and admin web UI.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in images without time zone files

	"go-clouddrive/internal/server"
	"go-clouddrive/internal/server/config"
	"go-clouddrive/internal/shared/version"
)

func main() {
	envFile := flag.String("env", ".env", "environment file to load (ignored if missing)")
	health := flag.Bool("healthcheck", false, "check that a running server on LISTEN_ADDR is healthy, then exit")
	flag.Parse()
	if *health {
		os.Exit(healthcheck(*envFile))
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))

	cfg, err := config.Load(*envFile)
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv, err := server.New(ctx, cfg, cfg.DBName)
	if err != nil {
		slog.Error("startup", "err", err)
		os.Exit(1)
	}
	defer srv.Store.Close()
	srv.RunBackground(ctx)

	hs := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()

	if cfg.TLSCert != "" {
		slog.Info("Go-CloudDrive server listening (HTTPS)", "addr", cfg.ListenAddr, "version", version.Version)
		err = hs.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
	} else {
		slog.Warn("TLS_CERT not set: serving plain HTTP, use only for local testing", "addr", cfg.ListenAddr, "version", version.Version)
		err = hs.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("http server", "err", err)
		os.Exit(1)
	}
}

// healthcheck is used by the container HEALTHCHECK (the image has no curl).
func healthcheck(envFile string) int {
	cfg, err := config.Load(envFile)
	if err != nil {
		return 1
	}
	_, port, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil {
		return 1
	}
	scheme := "http"
	if cfg.TLSCert != "" {
		scheme = "https"
	}
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // local probe only
	resp, err := hc.Get(scheme + "://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
