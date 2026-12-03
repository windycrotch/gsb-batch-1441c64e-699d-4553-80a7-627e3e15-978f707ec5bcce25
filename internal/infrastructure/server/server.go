package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/emoss08/gtc/internal/core/domain"
	"github.com/emoss08/gtc/internal/core/ports"
	"github.com/emoss08/gtc/internal/infrastructure/dlq"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Server struct {
	pprof      bool
	router     *chi.Mux
	httpServer *http.Server
	logger     *slog.Logger
	checker    HealthChecker
	backfill   ports.BackfillManager
	dlq        ports.DLQManager
	wal        WALInfo
	ui         fs.FS
	startedAt  time.Time
	sampler    *sampler
	info       InstanceInfo
	schema     SchemaHistory
	stalls     ports.StallReporter
	// shuttingDown is flipped by BeginShutdown/Stop; while set, DLQ
	// retry/discard requests are rejected with 503 and never reach the
	// queue, so a stopping process cannot change dead-letter state.
	shuttingDown atomic.Bool
}

// SchemaHistory exposes recently detected DDL changes to the dashboard.
type SchemaHistory interface {
	History() []domain.SchemaChange
}

// InstanceInfo is static build/config context surfaced to the dashboard.
type InstanceInfo struct {
	Version     string
	SlotName    string
	Publication string
}

type HealthChecker interface {
	IsReady() bool
	SinkStatuses() map[string]bool
}

type Config struct {
	Port int
	// Pprof mounts Go's profiler under /debug (CDC_PPROF_ENABLED).
	Pprof bool
}

type ServerParams struct {
	Config   Config
	Checker  HealthChecker
	Backfill ports.BackfillManager // nil when backfill is disabled
	DLQ      ports.DLQManager      // nil when the DLQ is disabled
	WAL      WALInfo               // reader state for /api/stats
	UI       fs.FS                 // embedded dashboard; nil disables it
	Schema   SchemaHistory         // detected DDL changes; nil disables /api/schema
	Stalls   ports.StallReporter   // sinks the pipeline is waiting for
	Info     InstanceInfo
	Logger   *slog.Logger
}

func New(p ServerParams) *Server {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(30 * time.Second))

	s := &Server{
		router:    r,
		logger:    p.Logger.With(slog.String("component", "http_server")),
		checker:   p.Checker,
		backfill:  p.Backfill,
		dlq:       p.DLQ,
		wal:       p.WAL,
		ui:        p.UI,
		startedAt: time.Now(),
		sampler:   newSampler(),
		info:      p.Info,
		schema:    p.Schema,
		stalls:    p.Stalls,
		pprof:     p.Config.Pprof,
		httpServer: &http.Server{
			Addr:         fmt.Sprintf(":%d", p.Config.Port),
			Handler:      r,
			ReadTimeout:  10 * time.Second,
			WriteTimeout: 10 * time.Second,
			IdleTimeout:  60 * time.Second,
		},
	}

	s.registerRoutes()
	return s
}

func (s *Server) registerRoutes() {
	s.router.Get("/health", s.handleHealth)
	s.router.Get("/readiness", s.handleReadiness)
	s.router.Handle("/metrics", promhttp.Handler())
	s.router.Get("/backfill", s.handleBackfillStatus)
	s.router.Post("/backfill", s.handleBackfillTrigger)
	s.router.Get("/dlq", s.handleDLQList)
	s.router.Post("/dlq/retry", s.handleDLQRetry)
	s.router.Post("/dlq/discard", s.handleDLQDiscard)
	s.router.Get("/api/stats", s.handleStats)
	s.router.Get("/api/history", s.handleHistory)
	s.router.Get("/api/schema", s.handleSchema)
	if s.pprof {
		s.router.Mount("/debug", middleware.Profiler())
	}

	if s.ui != nil {
		s.router.Get("/*", s.handleUI())
	}
}

// handleUI serves the embedded dashboard with an index.html fallback for
// client-side routes (chi gives static routes priority over the wildcard,
// so the API endpoints above are unaffected).
func (s *Server) handleUI() http.HandlerFunc {
	fileServer := http.FileServer(http.FS(s.ui))
	return func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path != "" {
			if f, err := s.ui.Open(path); err == nil {
				_ = f.Close()
				fileServer.ServeHTTP(w, r)
				return
			}
		}
		r.URL.Path = "/"
		fileServer.ServeHTTP(w, r)
	}
}

// Entry IDs contain characters that are awkward in URL paths (the LSN in
// "meilisearch:0/1A2B3C4"), so retry/discard take the ID in a JSON body.

// BeginShutdown closes the DLQ mutation gate: retry/discard handlers answer
// 503 from then on, regardless of the queue's state. It is idempotent and is
// invoked first thing in the FX OnStop hook (and by Stop), so requests that
// arrive while the process is stopping can neither be accepted nor mutate
// dead-letter entries. Read endpoints (/dlq list, /readiness, /api/stats)
// stay available.
func (s *Server) BeginShutdown() {
	s.shuttingDown.Store(true)
}

// writeDLQError encodes a machine-checkable DLQ API error. The stable "code"
// lets operators and tests distinguish not-found, shutdown and delivery
// failures without matching on the human-readable message.
func (s *Server) writeDLQError(w http.ResponseWriter, status int, code, message, id string) {
	w.Header().Set("Content-Type", "application/json")
	body := map[string]any{"error": message, "code": code}
	if id != "" {
		body["id"] = id
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// rejectDLQDuringShutdown reports whether the mutation gate is closed and
// writes the 503 response in that case.
func (s *Server) rejectDLQDuringShutdown(w http.ResponseWriter) bool {
	if !s.shuttingDown.Load() {
		return false
	}
	s.writeDLQError(w, http.StatusServiceUnavailable, "shutting_down",
		"service is shutting down; dead-letter retry and discard requests are rejected", "")
	return true
}

// classifyDLQRetryError maps a manager Retry/RetryAll failure to an HTTP
// status and stable code. A missing entry is 404 (the target does not exist);
// a closed shutdown gate is 503; anything else means the redelivery was
// attempted and failed (the entry remains queued), so 409.
func classifyDLQRetryError(err error) (int, string) {
	switch {
	case errors.Is(err, dlq.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, dlq.ErrShuttingDown) || errors.Is(err, domain.ErrShuttingDown):
		return http.StatusServiceUnavailable, "shutting_down"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return http.StatusServiceUnavailable, "request_canceled"
	default:
		return http.StatusConflict, "retry_failed"
	}
}

// classifyDLQDiscardError maps a Discard failure: a missing target is 404,
// shutdown/cancellation is 503, and a store failure is 500 (the discard did
// not take effect).
func classifyDLQDiscardError(err error) (int, string) {
	switch {
	case errors.Is(err, dlq.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, dlq.ErrShuttingDown) || errors.Is(err, domain.ErrShuttingDown):
		return http.StatusServiceUnavailable, "shutting_down"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return http.StatusServiceUnavailable, "request_canceled"
	default:
		return http.StatusInternalServerError, "discard_failed"
	}
}

func (s *Server) handleDLQList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.dlq == nil {
		s.writeDLQError(w, http.StatusNotImplemented, "disabled", "dead-letter queue is disabled", "")
		return
	}

	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}

	entries, err := s.dlq.List(r.Context(), limit)
	if err != nil {
		s.writeDLQError(w, http.StatusInternalServerError, "list_failed", err.Error(), "")
		return
	}
	// total comes from the same store as the entries so the dashboard's count
	// and the listed rows never drift after a retry/discard.
	total, err := s.dlq.Len(r.Context())
	if err != nil {
		s.writeDLQError(w, http.StatusInternalServerError, "count_failed", err.Error(), "")
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"total": total, "entries": entries})
}

func (s *Server) handleDLQRetry(w http.ResponseWriter, r *http.Request) {
	if s.rejectDLQDuringShutdown(w) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.dlq == nil {
		s.writeDLQError(w, http.StatusNotImplemented, "disabled", "dead-letter queue is disabled", "")
		return
	}

	var req struct {
		ID  string `json:"id"`
		All bool   `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeDLQError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body", "")
		return
	}

	switch {
	case req.All:
		result, err := s.dlq.RetryAll(r.Context())
		if err != nil {
			status, code := classifyDLQRetryError(err)
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":  err.Error(),
				"code":   code,
				"result": result,
			})
			return
		}
		// A sweep with any failure is a partial result: answer 207
		// Multi-Status and say so in the body; an all-success sweep is 200
		// with "success": true. The counts are always present and the
		// per-item failures name what stayed queued.
		if result.Failed > 0 {
			w.WriteHeader(http.StatusMultiStatus)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_ = json.NewEncoder(w).Encode(result)
	case req.ID != "":
		if err := s.dlq.Retry(r.Context(), req.ID); err != nil {
			status, code := classifyDLQRetryError(err)
			s.writeDLQError(w, status, code, err.Error(), req.ID)
			return
		}
		// Distinct, checkable success body: the id is echoed and the entry
		// has been removed from the queue.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "retried",
			"id":     req.ID,
		})
	default:
		s.writeDLQError(w, http.StatusBadRequest, "bad_request",
			`provide {"id":"..."} or {"all":true}`, "")
	}
}

func (s *Server) handleDLQDiscard(w http.ResponseWriter, r *http.Request) {
	if s.rejectDLQDuringShutdown(w) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.dlq == nil {
		s.writeDLQError(w, http.StatusNotImplemented, "disabled", "dead-letter queue is disabled", "")
		return
	}

	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		s.writeDLQError(w, http.StatusBadRequest, "bad_request", `provide {"id":"..."}`, "")
		return
	}

	if err := s.dlq.Discard(r.Context(), req.ID); err != nil {
		status, code := classifyDLQDiscardError(err)
		s.writeDLQError(w, status, code, err.Error(), req.ID)
		return
	}
	// Distinct, checkable success body; the entry is gone from the list.
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "discarded",
		"id":     req.ID,
	})
}

func (s *Server) handleBackfillStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.backfill == nil {
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(`{"error":"backfill is disabled"}`))
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"tables": s.backfill.Status()})
}

func (s *Server) handleBackfillTrigger(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.backfill == nil {
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(`{"error":"backfill is disabled"}`))
		return
	}

	var req struct {
		Table string `json:"table"`
		All   bool   `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid JSON body"}`))
		return
	}

	switch {
	case req.All:
		// "All" replays every published table, including completed ones;
		// skipping those would make the request a silent no-op.
		queued, err := s.backfill.ReplayAll(r.Context())
		if err != nil {
			s.writeBackfillError(w, err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "enqueued", "tables": queued})
		return
	case req.Table != "":
		schema, table := "public", req.Table
		if idx := strings.IndexByte(req.Table, '.'); idx > 0 {
			schema, table = req.Table[:idx], req.Table[idx+1:]
		}
		if err := s.backfill.EnqueueTable(schema, table); err != nil {
			s.writeBackfillError(w, err)
			return
		}
	default:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"provide {\"table\":\"schema.table\"} or {\"all\":true}"}`))
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"status":"enqueued"}`))
}

func (s *Server) writeBackfillError(w http.ResponseWriter, err error) {
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"healthy"}`))
}

type readinessResponse struct {
	Status         string             `json:"status"`
	StalledSinks   []domain.SinkStall `json:"stalled_sinks,omitempty"`
	UnhealthySinks []string           `json:"unhealthy_sinks,omitempty"`
}

// readiness reports whether GTC is ready: the stream is live, every sink's
// last health check passed, and no sink is holding the stream. It names the
// sinks that are not.
func (s *Server) readiness() readinessResponse {
	resp := readinessResponse{Status: "ready"}
	if s.stalls != nil {
		resp.StalledSinks = s.stalls.Stalls()
	}
	ready := s.checker != nil && s.checker.IsReady()
	if s.checker != nil {
		for name, healthy := range s.checker.SinkStatuses() {
			if !healthy {
				resp.UnhealthySinks = append(resp.UnhealthySinks, name)
			}
		}
		slices.Sort(resp.UnhealthySinks)
	}
	if !ready || len(resp.StalledSinks) > 0 {
		resp.Status = "not_ready"
	}
	return resp
}

func (s *Server) handleReadiness(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	resp := s.readiness()
	if resp.Status != "ready" {
		w.WriteHeader(http.StatusServiceUnavailable)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) Start() error {
	s.logger.Info("starting HTTP server", slog.String("addr", s.httpServer.Addr))
	go s.sampler.run()
	if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func (s *Server) Stop(ctx context.Context) error {
	s.logger.Info("stopping HTTP server")
	// Close the DLQ mutation gate before the listener shuts down so no
	// retry/discard can mutate the queue during the stop sequence.
	s.BeginShutdown()
	s.sampler.close()
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) Router() *chi.Mux {
	return s.router
}
