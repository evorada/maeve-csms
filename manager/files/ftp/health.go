// SPDX-License-Identifier: Apache-2.0

package ftp

import (
	"context"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/exp/slog"
)

// healthTimeout bounds the checks of /health.
const healthTimeout = 2 * time.Second

var (
	sessions = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "maeve_ftp_sessions",
		Help: "Control connections of the FTP ingress that are open.",
	})
	refusedConnections = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_ftp_refused_connections_total",
		Help: "Connections to the FTP ingress that were answered with 421: the file service was not ready, or there were max_clients connections.",
	})
	failedLogins = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_ftp_failed_logins_total",
		Help: "Logins to the FTP ingress that were refused.",
	})
	uploads = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_ftp_uploads_total",
		Help: "Files that charge stations uploaded through the FTP ingress.",
	})
	failedUploads = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_ftp_failed_uploads_total",
		Help: "Uploads through the FTP ingress that failed: too large, empty, broken off, or not stored.",
	})
	downloads = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_ftp_downloads_total",
		Help: "Firmware downloads through the FTP ingress that sent the last byte of the file.",
	})
	receivedBytes = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_ftp_received_bytes_total",
		Help: "Bytes that the FTP ingress received in uploads.",
	})
	sentBytes = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_ftp_sent_bytes_total",
		Help: "Bytes that the FTP ingress sent in downloads.",
	})
)

// HealthHandler serves /health and /metrics of the FTP ingress. /health answers 200 when
// the file service is ready, the database answers and the bucket of the object store can
// be reached, and 503 otherwise; why goes to the log.
func (s *Server) HealthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.Handle("GET /metrics", promhttp.Handler())
	return mux
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
	defer cancel()
	if err := s.check(ctx); err != nil {
		slog.Warn("the FTP ingress is not healthy", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"UNAVAILABLE"}`))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"OK"}`))
}

// check returns why the FTP ingress cannot serve, nil when it can.
func (s *Server) check(ctx context.Context) error {
	svc, err := s.Files.Service()
	if err != nil {
		return err
	}
	// not every store and object store can say whether it works
	if db, ok := svc.Store.(interface{ Health(context.Context) error }); ok {
		if err := db.Health(ctx); err != nil {
			return err
		}
	}
	if bucket, ok := svc.Objects.(interface{ CheckBucket(context.Context) error }); ok {
		if err := bucket.CheckBucket(ctx); err != nil {
			return err
		}
	}
	return nil
}
