// Package server exposes the dashboard and JSON/SSE API on loopback.
//
// Threat model: the daemon runs as the user and can signal the user's
// processes, so the API must not be drivable by (a) web pages in the user's
// browser or (b) other local users. Hence:
//   - every /api route needs the bearer token (other local users can reach
//     127.0.0.1 but cannot read the 0600 token file);
//   - the token is never served by the daemon; the UI receives it in the URL
//     fragment, which browsers do not send to servers;
//   - Host must be a loopback name (defeats DNS rebinding);
//   - no CORS headers are set, and the custom Authorization header forces a
//     preflight that fails, so cross-origin pages cannot call the API.
//
// EventSource cannot set headers, so /api/v1/stream also accepts ?token=.
package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ntkumar/agentctl/internal/monitor"
	"github.com/ntkumar/agentctl/internal/usage"
)

// Server wires HTTP handlers to the monitor.
type Server struct {
	mon   *monitor.Monitor
	hub   *monitor.Hub
	token []byte
	ui    fs.FS
	log   *slog.Logger
	usage *usage.Tracker // optional; /api/v1/usage answers 503 without it
}

// New returns a Server. ui must contain index.html.
func New(mon *monitor.Monitor, hub *monitor.Hub, token string, ui fs.FS, log *slog.Logger) *Server {
	return &Server{mon: mon, hub: hub, token: []byte(token), ui: ui, log: log}
}

// SetUsage enables the usage-history endpoint.
func (s *Server) SetUsage(u *usage.Tracker) { s.usage = u }

// Handler builds the root handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", s.static())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.Handle("GET /api/v1/state", s.auth(false, http.HandlerFunc(s.getState)))
	mux.Handle("GET /api/v1/events", s.auth(false, http.HandlerFunc(s.getEvents)))
	mux.Handle("GET /api/v1/usage", s.auth(false, http.HandlerFunc(s.getUsage)))
	mux.Handle("GET /api/v1/stream", s.auth(true, http.HandlerFunc(s.stream)))
	mux.Handle("POST /api/v1/agents/{id}/control", s.auth(false, http.HandlerFunc(s.postControl)))
	mux.Handle("POST /api/v1/report", s.auth(false, http.HandlerFunc(s.postReport)))
	return s.hostGuard(securityHeaders(mux))
}

func (s *Server) static() http.Handler {
	fsrv := http.FileServer(http.FS(s.ui))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/index.html", "/app.js", "/style.css":
			w.Header().Set("Cache-Control", "no-cache")
			fsrv.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// hostGuard rejects requests whose Host is not a loopback name or address.
func (s *Server) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		ok := host == "localhost"
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			ok = true
		}
		if !ok {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) auth(allowQuery bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got string
		if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			got = v
		} else if allowQuery {
			got = r.URL.Query().Get("token")
		}
		if len(s.token) == 0 || subtle.ConstantTimeCompare([]byte(got), s.token) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="agentctl"`)
			writeErr(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *Server) getState(w http.ResponseWriter, _ *http.Request) {
	st := s.hub.Latest()
	if st == nil {
		writeErr(w, http.StatusServiceUnavailable, "first scan not finished")
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) getEvents(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseUint(r.URL.Query().Get("since"), 10, 64)
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 || limit > 1000 {
		limit = 200
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": s.hub.Since(since, limit)})
}

// maxUsageDays caps the requested window (ten years); 0 means everything.
const maxUsageDays = 3650

func (s *Server) getUsage(w http.ResponseWriter, r *http.Request) {
	if s.usage == nil {
		writeErr(w, http.StatusServiceUnavailable, "usage history is not enabled")
		return
	}
	if v := r.URL.Query().Get("hours"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > usage.MaxHours || r.URL.Query().Has("days") {
			writeErr(w, http.StatusBadRequest, "hours must be an integer from 1 to "+strconv.Itoa(usage.MaxHours)+", without days")
			return
		}
		writeJSON(w, http.StatusOK, s.usage.HourlySnapshot(n))
		return
	}
	days := 30
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > maxUsageDays {
			writeErr(w, http.StatusBadRequest, "days must be an integer from 0 (all) to "+strconv.Itoa(maxUsageDays))
			return
		}
		days = n
	}
	writeJSON(w, http.StatusOK, s.usage.Snapshot(days))
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")

	ch, cancel := s.hub.Subscribe()
	defer cancel()

	send := func(name string, v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return false
		}
		if _, err := io.WriteString(w, "event: "+name+"\ndata: "); err != nil {
			return false
		}
		if _, err := w.Write(b); err != nil {
			return false
		}
		if _, err := io.WriteString(w, "\n\n"); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	// Replay recent history so a fresh tab has context; Last-Event-ID lets
	// a reconnecting EventSource resume without duplicates.
	since, _ := strconv.ParseUint(r.Header.Get("Last-Event-ID"), 10, 64)
	lastSeq := since
	for _, e := range s.hub.Since(since, 300) {
		_, _ = io.WriteString(w, "id: "+strconv.FormatUint(e.Seq, 10)+"\n")
		if !send("event", e) {
			return
		}
		lastSeq = e.Seq
	}
	if st := s.hub.Latest(); st != nil && !send("state", st) {
		return
	}
	keep := time.NewTicker(20 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keep.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			fl.Flush()
		case m, ok := <-ch:
			if !ok {
				return
			}
			switch {
			case m.Event != nil:
				if m.Event.Seq <= lastSeq { // already replayed above
					continue
				}
				lastSeq = m.Event.Seq
				_, _ = io.WriteString(w, "id: "+strconv.FormatUint(m.Event.Seq, 10)+"\n")
				if !send("event", m.Event) {
					return
				}
			case m.State != nil:
				if !send("state", m.State) {
					return
				}
			}
		}
	}
}

type controlReq struct {
	Action string `json:"action"`
	Tree   bool   `json:"tree"`
}

func (s *Server) postControl(w http.ResponseWriter, r *http.Request) {
	var req controlReq
	if err := decode(w, r, &req, 4<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	id := r.PathValue("id")
	err := s.mon.Control(id, req.Action, req.Tree)
	switch {
	case err == nil:
		s.log.Info("control", "agent", id, "action", req.Action, "tree", req.Tree)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case errors.Is(err, monitor.ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, monitor.ErrNotAllowed):
		writeErr(w, http.StatusForbidden, err.Error())
	default:
		s.log.Warn("control failed", "agent", id, "action", req.Action, "err", err)
		writeErr(w, http.StatusConflict, err.Error())
	}
}

func (s *Server) postReport(w http.ResponseWriter, r *http.Request) {
	var rep monitor.Report
	if err := decode(w, r, &rep, 1<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.mon.Ingest(rep); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, monitor.ErrInvalidReport) {
			code = http.StatusBadRequest
		}
		writeErr(w, code, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func decode(w http.ResponseWriter, r *http.Request, v any, max int64) error {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		return errors.New("content-type must be application/json")
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, max))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data after JSON object")
	}
	return nil
}
