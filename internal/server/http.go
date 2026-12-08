package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

// apiError 是带错误码的内部错误（映射到统一信封）。
type apiError struct {
	code string
	msg  string
}

func (e *apiError) Error() string { return e.msg }

func newAPIError(code, msg string) *apiError { return &apiError{code: code, msg: msg} }

// Server 装配 Service + 鉴权表 + 路由。
type Server struct {
	svc    *Service
	tokens *TokenIndex
	log    *slog.Logger
	mux    *http.ServeMux
}

// NewServer 建 HTTP 服务。
func NewServer(svc *Service, tokens *TokenIndex, log *slog.Logger) *Server {
	s := &Server{svc: svc, tokens: tokens, log: log, mux: http.NewServeMux()}
	s.routes()
	return s
}

// ServeHTTP 实现 http.Handler。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("POST /v1/ingest", s.withAuth(s.handleIngest))
	s.mux.HandleFunc("POST /v1/retrieve", s.withAuth(s.handleRetrieve))
	s.mux.HandleFunc("POST /v1/resolve", s.withAuth(s.handleResolve))
	s.mux.HandleFunc("POST /v1/feedback", s.withAuth(s.handleFeedback))
	s.mux.HandleFunc("GET /v1/feedback/state", s.withAuth(s.handleFeedbackState))
	s.mux.HandleFunc("GET /v1/feedback/replay", s.withAuth(s.handleFeedbackReplay))
	s.mux.HandleFunc("POST /v1/feedback/regression", s.withAuth(s.handleFeedbackRegression))
	s.mux.HandleFunc("POST /v1/feedback/rollback", s.withAuth(s.handleFeedbackRollback))
	s.mux.HandleFunc("/v1/entries", s.withAuth(s.handleEntries))
	s.mux.HandleFunc("GET /v1/projects", s.withAuth(s.handleProjects))
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
}

type ctxKey int

const claimsKey ctxKey = 1

func (s *Server) withAuth(next func(http.ResponseWriter, *http.Request, Claims)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cl, aerr := s.authenticate(r)
		if aerr != nil {
			writeErr(w, aerr)
			return
		}
		next(w, r, cl)
	}
}

// authenticate 解析 Bearer token → claims。无 token→401，未知 token→401。
func (s *Server) authenticate(r *http.Request) (Claims, *apiError) {
	h := r.Header.Get("Authorization")
	if h == "" || !strings.HasPrefix(h, "Bearer ") {
		return Claims{}, &apiError{code: "unauthorized", msg: "缺少 Authorization: Bearer <token>"}
	}
	tok := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	cl, ok := s.tokens.Lookup(tok)
	if !ok {
		return Claims{}, &apiError{code: "unauthorized", msg: "token 无效"}
	}
	return cl, nil
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request, cl Claims) {
	var req model.IngestRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, &apiError{code: "bad_request", msg: err.Error()})
		return
	}
	resp, err := s.svc.Ingest(r.Context(), cl, req)
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRetrieve(w http.ResponseWriter, r *http.Request, cl Claims) {
	var req model.RetrieveRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, &apiError{code: "bad_request", msg: err.Error()})
		return
	}
	resp, err := s.svc.Retrieve(r.Context(), cl, req)
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request, cl Claims) {
	var req model.ResolveRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, &apiError{code: "bad_request", msg: err.Error()})
		return
	}
	resp, err := s.svc.Resolve(r.Context(), cl, req)
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleFeedback(w http.ResponseWriter, r *http.Request, cl Claims) {
	var req model.FeedbackRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, &apiError{code: "bad_request", msg: err.Error()})
		return
	}
	resp, err := s.svc.Feedback(r.Context(), cl, req)
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleFeedbackState(w http.ResponseWriter, r *http.Request, cl Claims) {
	query := r.URL.Query()
	resp, err := s.svc.FeedbackState(cl, query.Get("scope"), query.Get("ref"), query.Get("entity_id"))
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleFeedbackReplay(w http.ResponseWriter, r *http.Request, cl Claims) {
	query := r.URL.Query()
	filter := feedback.ReplayFilter{
		TraceID: query.Get("trace_id"), Doc: query.Get("doc"),
		EntityID: query.Get("entity_id"), Scope: query.Get("scope"),
		ExpectedStateHash: query.Get("expected_state_hash"),
	}
	if raw := query.Get("expected_state_version"); raw != "" {
		version, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || version < 0 {
			writeErr(w, &apiError{code: "bad_request", msg: "expected_state_version must be a non-negative integer"})
			return
		}
		filter.ExpectedStateVersion = version
		filter.HasExpectedStateVersion = true
	}
	resp, err := s.svc.FeedbackReplay(cl, filter)
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleFeedbackRegression(w http.ResponseWriter, r *http.Request, cl Claims) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeErr(w, &apiError{code: "bad_request", msg: err.Error()})
		return
	}
	var req model.FeedbackRegressionRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			writeErr(w, &apiError{code: "bad_request", msg: err.Error()})
			return
		}
	}
	// The gate arms are validated on the **raw** document: a missing metric
	// field must be rejected instead of being read as 0/0 (an all-zero arm
	// compares equal to another all-zero arm → false "pass").
	if err := validateFeedbackRegressionArms(raw, &req); err != nil {
		writeErr(w, &apiError{code: "bad_request", msg: err.Error()})
		return
	}
	resp, err := s.svc.FeedbackRegression(r.Context(), cl, req)
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// validateFeedbackRegressionArms strictly validates the two gate arms of a
// regression request.
//
// The arms are parsed with feedback.ParseGateMetrics, which enforces the
// contract marker, the presence of every metric field, questions > 0 and sane
// counts. A rejected arm is a client error (400).
//
// A client may keep the contract marker at the request level (instead of
// inside each arm); that marker is injected into an arm that does not carry
// one before the arm is validated.
func validateFeedbackRegressionArms(raw []byte, req *model.FeedbackRegressionRequest) error {
	if len(raw) == 0 {
		return nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("feedback: parse regression request: %w", err)
	}
	requestSchema := strings.TrimSpace(req.SchemaVersion)
	for _, arm := range []string{"baseline", "candidate"} {
		payload, ok := envelope[arm]
		if !ok || len(payload) == 0 {
			// A missing arm is rejected by the service (schema marker missing).
			continue
		}
		if requestSchema != "" && metricsSchemaVersion(payload) == "" {
			payload = injectMetricsSchemaVersion(payload, requestSchema)
		}
		metrics, err := feedback.ParseGateMetrics(payload)
		if err != nil {
			return fmt.Errorf("feedback: %s: %w", arm, err)
		}
		switch arm {
		case "baseline":
			req.Baseline = model.FeedbackMetrics{
				SchemaVersion: metricsSchemaVersion(payload),
				Questions:     metrics.Questions, GT: model.FeedbackMetric(metrics.GT),
				CurrentRecall: model.FeedbackMetric(metrics.CurrentRecall), MachineOK: model.FeedbackMetric(metrics.MachineOK),
				A0: model.FeedbackMetric(metrics.A0), A3: model.FeedbackMetric(metrics.A3), A4: model.FeedbackMetric(metrics.A4),
				CrossTalk: model.FeedbackMetric(metrics.CrossTalk), OutDomain: model.FeedbackMetric(metrics.OutDomain),
				Noise: model.FeedbackMetric(metrics.Noise), InPlaceUnused: model.FeedbackMetric(metrics.InPlaceUnused),
			}
		case "candidate":
			req.Candidate = model.FeedbackMetrics{
				SchemaVersion: metricsSchemaVersion(payload),
				Questions:     metrics.Questions, GT: model.FeedbackMetric(metrics.GT),
				CurrentRecall: model.FeedbackMetric(metrics.CurrentRecall), MachineOK: model.FeedbackMetric(metrics.MachineOK),
				A0: model.FeedbackMetric(metrics.A0), A3: model.FeedbackMetric(metrics.A3), A4: model.FeedbackMetric(metrics.A4),
				CrossTalk: model.FeedbackMetric(metrics.CrossTalk), OutDomain: model.FeedbackMetric(metrics.OutDomain),
				Noise: model.FeedbackMetric(metrics.Noise), InPlaceUnused: model.FeedbackMetric(metrics.InPlaceUnused),
			}
		}
	}
	return nil
}

// metricsSchemaVersion reads the contract marker of a raw gate-metrics arm.
func metricsSchemaVersion(payload []byte) string {
	var header struct {
		SchemaVersion string `json:"schema_version"`
	}
	if err := json.Unmarshal(payload, &header); err != nil {
		return ""
	}
	return strings.TrimSpace(header.SchemaVersion)
}

// injectMetricsSchemaVersion adds the contract marker to a raw gate-metrics arm
// that does not carry one (the request-level marker is the fallback).
func injectMetricsSchemaVersion(payload []byte, schemaVersion string) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return payload
	}
	marker, err := json.Marshal(schemaVersion)
	if err != nil {
		return payload
	}
	fields["schema_version"] = marker
	merged, err := json.Marshal(fields)
	if err != nil {
		return payload
	}
	return merged
}

func (s *Server) handleFeedbackRollback(w http.ResponseWriter, r *http.Request, cl Claims) {
	var req model.FeedbackRollbackRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, &apiError{code: "bad_request", msg: err.Error()})
		return
	}
	resp, err := s.svc.FeedbackRollback(r.Context(), cl, req)
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleEntries(w http.ResponseWriter, r *http.Request, cl Claims) {
	var req model.EntriesRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, &apiError{code: "bad_request", msg: err.Error()})
		return
	}
	resp, err := s.svc.Entries(r.Context(), cl, req)
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request, cl Claims) {
	resp, err := s.svc.Projects(cl)
	if err != nil {
		writeErr(w, mapErr(err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---- 辅助 ----

func decode(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, v)
}

// mapErr 把内部错误映射为带码 apiError（ErrUnsupported→400 unsupported；forbidden→403）。
func mapErr(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	if errors.Is(err, vector.ErrUnsupported) {
		return &apiError{code: "unsupported_filter", msg: err.Error()}
	}
	if errors.Is(err, store.ErrEventConflict) {
		return &apiError{code: "conflict", msg: err.Error()}
	}
	if strings.Contains(err.Error(), "越权") {
		return &apiError{code: "forbidden", msg: err.Error()}
	}
	return &apiError{code: "internal", msg: err.Error()}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, ae *apiError) {
	status := http.StatusInternalServerError
	switch ae.code {
	case "unauthorized":
		status = http.StatusUnauthorized
	case "forbidden":
		status = http.StatusForbidden
	case "bad_request", "unsupported_filter":
		status = http.StatusBadRequest
	case "conflict":
		status = http.StatusConflict
	}
	writeJSON(w, status, model.ErrorBody{Error: model.ErrorDetail{Code: ae.code, Message: ae.msg}})
}
