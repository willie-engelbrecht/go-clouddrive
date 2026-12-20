// Package server wires the Go-CloudDrive server together.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"go-clouddrive/internal/server/admin"
	"go-clouddrive/internal/server/api"
	"go-clouddrive/internal/server/backup"
	"go-clouddrive/internal/server/config"
	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/server/metrics"
	"go-clouddrive/internal/server/storage"
)

type Server struct {
	Cfg     *config.Config
	Store   *db.Store
	Storage *storage.Storage
	Metrics *metrics.Metrics
	Backups *backup.Backups // nil when backups are off
	S3      *backup.S3
	Handler http.Handler
}

// New opens the database, prepares storage and builds the HTTP handler.
func New(ctx context.Context, cfg *config.Config, dbName string) (*Server, error) {
	store, err := db.Open(ctx, cfg.DSN(dbName), 60*time.Second)
	if err != nil {
		return nil, err
	}
	if err := store.EnsureAdmin(ctx, cfg.AdminUser, cfg.AdminPassword); err != nil {
		store.Close()
		return nil, err
	}
	st := storage.New(store)
	if err := st.EnsureDefaultVolume(ctx, cfg.DefaultVolumePath); err != nil {
		store.Close()
		return nil, err
	}
	m := metrics.New()
	mux := http.NewServeMux()
	hub := api.NewHub()
	s3 := &backup.S3{Store: store, Storage: st, Notify: hub.Notify, NotifyUser: hub.NotifyUser, DefaultVolume: cfg.DefaultVolumePath}
	hub.OnChange = s3.Changed
	(&api.API{Store: store, Storage: st, Metrics: m, Hub: hub, Limiter: api.NewLimiter(cfg.MaxTransfersPerUser)}).Register(mux)
	inst, err := admin.NewInstall(cfg.ClientsDir, cfg.PublicURL, cfg.TLSCert)
	if err != nil {
		store.Close()
		return nil, err
	}
	adm, err := admin.New(store, m, cfg.TLSCert != "", inst)
	if err != nil {
		store.Close()
		return nil, err
	}
	var bk *backup.Backups
	if cfg.BackupDir != "" {
		bk = &backup.Backups{DB: store.DB, Dir: cfg.BackupDir, Keep: cfg.BackupKeep}
		adm.Backups = bk
	}
	adm.S3 = s3
	adm.Register(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := store.DB.PingContext(r.Context()); err != nil {
			http.Error(w, "db: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok"))
	})
	return &Server{Cfg: cfg, Store: store, Storage: st, Metrics: m, Backups: bk, S3: s3, Handler: logRequests(mux)}, nil
}

// RunBackground starts metrics flushing, blob GC and session cleanup.
func (s *Server) RunBackground(ctx context.Context) {
	go s.Metrics.Run(ctx, s.Store)
	go s.Storage.RunGC(ctx, 10*time.Minute, 5*time.Minute)
	go s.Storage.RunOrphanSweep(ctx)
	if s.Backups != nil {
		go s.Backups.Run(ctx)
	}
	go s.S3.Run(ctx)
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			s.Store.PurgeExpiredSessions(ctx)
			if err := s.Store.PurgeMetrics(ctx, time.Now().Add(-db.MetricsRetention)); err != nil {
				slog.Error("purge old metrics", "err", err)
			}
			if n, err := s.Store.PurgeVersions(ctx, time.Now().AddDate(0, 0, -s.Cfg.VersionRetentionDays)); err != nil {
				slog.Error("purge old file versions", "err", err)
			} else if n > 0 {
				slog.Info("purged old file versions", "count", n)
			}
			s.Storage.ExpireUploads(ctx, time.Now().Add(-24*time.Hour))
			if n, err := s.Store.PruneSpaceKeys(ctx); err != nil {
				slog.Error("prune old space keys", "err", err)
			} else if n > 0 {
				slog.Info("pruned old space keys", "count", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController and websocket.Accept reach the
// underlying writer (needed for hijacking).
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		h.ServeHTTP(sw, r)
		if sw.status >= 400 || time.Since(start) > 5*time.Second {
			slog.Info("http", "method", r.Method, "path", r.URL.Path, "status", sw.status, "dur", time.Since(start).Round(time.Millisecond))
		}
	})
}
