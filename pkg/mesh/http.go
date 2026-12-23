package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/rs/zerolog"
)

// HTTPServer is a thin LOCAL control socket. The govern CLI talks to its own
// node over this API; the node then fans the request out across the mesh via
// libp2p streams. It is intended to
// listen on localhost only – it is not the node-to-node transport.
type HTTPServer struct {
	service *Service
	server  *http.Server
	logger  zerolog.Logger
}

func NewHTTPServer(service *Service, addr string, logger zerolog.Logger) *HTTPServer {
	h := &HTTPServer{
		service: service,
		logger:  logger.With().Str("component", "mesh-http").Logger(),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/status", h.handleStatus)
	mux.HandleFunc("/nodes", h.handleNodes)
	mux.HandleFunc("/jobs/start", h.handleJobStart) // POST signed command: start a job on its targets
	mux.HandleFunc("/jobs/query", h.handleJobQuery) // POST signed query: a job's state/output
	mux.HandleFunc("/jobs/list", h.handleJobList)   // POST signed query: jobs dispatched here
	mux.HandleFunc("/auth", h.handleAuth)           // GET trust state; POST signed auth records

	h.server = &http.Server{Addr: addr, Handler: mux}
	return h
}

func (h *HTTPServer) Start() error {
	h.logger.Info().Str("addr", h.server.Addr).Msg("starting local control socket")
	return h.server.ListenAndServe()
}

func (h *HTTPServer) Stop(ctx context.Context) error {
	h.logger.Info().Msg("stopping local control socket")
	return h.server.Shutdown(ctx)
}

func (h *HTTPServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, h.service.GetStatus())
}

func (h *HTTPServer) handleNodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, h.service.GetNodes())
}

// Query parameters of /jobs/start and /jobs/query:
//
//	wait=1     return once every target has finished (default: once each has
//	           confirmed it has the job, or for a query, its current state)
//	stream=1   answer with newline-delimited JobEvents, including output,
//	           ending with an EventStatus event, instead of one JobStatus
//	timeout=N  give up waiting after N seconds (0 or absent: no limit; the
//	           jobs keep running either way)
func jobParams(r *http.Request) (JobOptions, bool, time.Duration) {
	q := r.URL.Query()
	stream := q.Get("stream") == "1"
	opts := JobOptions{Follow: q.Get("wait") == "1", Output: stream}
	var timeout time.Duration
	if t, err := strconv.Atoi(q.Get("timeout")); err == nil && t > 0 {
		timeout = time.Duration(t) * time.Second
	}
	return opts, stream, timeout
}

func (h *HTTPServer) handleJobStart(w http.ResponseWriter, r *http.Request) {
	var sc SignedCommand
	if !decodePost(w, r, &sc) {
		return
	}
	h.serveJob(w, r, func(ctx context.Context, opts JobOptions, emit func(JobEvent)) (*JobStatus, error) {
		return h.service.StartJob(ctx, &sc, opts, emit)
	})
}

func (h *HTTPServer) handleJobQuery(w http.ResponseWriter, r *http.Request) {
	var sq SignedJobQuery
	if !decodePost(w, r, &sq) {
		return
	}
	h.serveJob(w, r, func(ctx context.Context, opts JobOptions, emit func(JobEvent)) (*JobStatus, error) {
		return h.service.QueryJob(ctx, &sq, opts, emit)
	})
}

func (h *HTTPServer) handleJobList(w http.ResponseWriter, r *http.Request) {
	var sq SignedJobQuery
	if !decodePost(w, r, &sq) {
		return
	}
	jobs, err := h.service.ListJobs(&sq)
	if err != nil {
		http.Error(w, err.Error(), errorStatus(err))
		return
	}
	writeJSON(w, jobs)
}

// serveJob runs a job start/query and writes its status, or streams its events.
func (h *HTTPServer) serveJob(w http.ResponseWriter, r *http.Request, run func(context.Context, JobOptions, func(JobEvent)) (*JobStatus, error)) {
	opts, stream, timeout := jobParams(r)
	ctx := r.Context()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var emit func(JobEvent)
	if stream {
		enc := json.NewEncoder(w)
		flusher, _ := w.(http.Flusher)
		started := false
		emit = func(ev JobEvent) {
			if !started {
				w.Header().Set("Content-Type", "application/x-ndjson")
				started = true
			}
			_ = enc.Encode(ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}

	status, err := run(ctx, opts, emit)
	if err != nil {
		// only returned before any event was sent
		h.logger.Warn().Err(err).Msg("job request refused")
		http.Error(w, err.Error(), errorStatus(err))
		return
	}
	if stream {
		emit(JobEvent{Type: EventStatus, Status: status})
		return
	}
	writeJSON(w, status)
}

func errorStatus(err error) int {
	switch {
	case errors.Is(err, ErrUntrustedOperator), errors.Is(err, ErrCommandExpired),
		errors.Is(err, ErrBadSignature), errors.Is(err, ErrWrongCluster):
		return http.StatusForbidden
	case errors.Is(err, ErrUnknownJob):
		return http.StatusNotFound
	case errors.Is(err, ErrJobExists):
		return http.StatusConflict
	default:
		return http.StatusBadRequest
	}
}

func decodePost(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxCommandSize)).Decode(v); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return false
	}
	return true
}

// AuthRequest is the body of POST /auth.
type AuthRequest struct {
	Records []*SignedAuthRecord `json:"records"`
}

// AuthResponse answers POST /auth.
type AuthResponse struct {
	Added int `json:"added"`
}

// handleAuth returns the trust state (GET) or accepts operator-signed auth
// records and gossips them (POST). Unsigned or untrusted records are refused,
// so this needs no other authentication.
func (h *HTTPServer) handleAuth(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, h.service.AuthState())
	case http.MethodPost:
		var req AuthRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, maxSyncMessage)).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
		n, err := h.service.PublishAuth(r.Context(), req.Records)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		writeJSON(w, AuthResponse{Added: n})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// Client is the CLI-side helper for talking to a local node's control socket.
type Client struct {
	baseURL string
	client  *http.Client
	logger  zerolog.Logger
}

func NewClient(baseURL string, logger zerolog.Logger) *Client {
	return &Client{
		baseURL: baseURL,
		// no client timeout: waiting on a job can take as long as the
		// job; callers bound requests with their context
		client: &http.Client{},
		logger: logger.With().Str("component", "mesh-client").Logger(),
	}
}

func (c *Client) GetStatus(ctx context.Context) (*MeshStatus, error) {
	var status MeshStatus
	if err := c.getJSON(ctx, "/status", &status); err != nil {
		return nil, err
	}
	return &status, nil
}

func (c *Client) GetNodes(ctx context.Context) ([]Node, error) {
	var nodes []Node
	if err := c.getJSON(ctx, "/nodes", &nodes); err != nil {
		return nil, err
	}
	return nodes, nil
}

// GetAuth returns the node's trust state.
func (c *Client) GetAuth(ctx context.Context) (*AuthState, error) {
	var st AuthState
	if err := c.getJSON(ctx, "/auth", &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// PublishAuth hands signed auth records to the node, which gossips them.
func (c *Client) PublishAuth(ctx context.Context, records []*SignedAuthRecord) (int, error) {
	var resp AuthResponse
	if err := c.postJSON(ctx, "/auth", AuthRequest{Records: records}, &resp); err != nil {
		return 0, err
	}
	return resp.Added, nil
}

// JobRequestOptions controls a job start/query on the control socket.
type JobRequestOptions struct {
	// Wait returns once every target has finished.
	Wait bool
	// Timeout stops waiting after this long (0: no limit). The jobs keep
	// running either way.
	Timeout time.Duration
}

func (o JobRequestOptions) query(stream bool) string {
	v := url.Values{}
	if o.Wait {
		v.Set("wait", "1")
	}
	if stream {
		v.Set("stream", "1")
	}
	if o.Timeout > 0 {
		v.Set("timeout", strconv.Itoa(int(o.Timeout.Seconds())))
	}
	return "?" + v.Encode()
}

// StartJob starts a signed command as a job on the members its Target selects.
// With onEvent set, events (including output) are passed to it as they arrive.
func (c *Client) StartJob(ctx context.Context, sc *SignedCommand, opts JobRequestOptions, onEvent func(JobEvent)) (*JobStatus, error) {
	return c.jobRequest(ctx, "/jobs/start", sc, opts, onEvent)
}

// QueryJob reports on a job the connected node dispatched.
func (c *Client) QueryJob(ctx context.Context, sq *SignedJobQuery, opts JobRequestOptions, onEvent func(JobEvent)) (*JobStatus, error) {
	return c.jobRequest(ctx, "/jobs/query", sq, opts, onEvent)
}

// ListJobs lists the jobs the connected node dispatched.
func (c *Client) ListJobs(ctx context.Context, sq *SignedJobQuery) ([]JobSummary, error) {
	var out []JobSummary
	if err := c.postJSON(ctx, "/jobs/list", sq, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) jobRequest(ctx context.Context, path string, body any, opts JobRequestOptions, onEvent func(JobEvent)) (*JobStatus, error) {
	stream := onEvent != nil
	resp, err := c.post(ctx, path+opts.query(stream), body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	if !stream {
		var st JobStatus
		if err := dec.Decode(&st); err != nil {
			return nil, err
		}
		return &st, nil
	}
	for {
		var ev JobEvent
		if err := dec.Decode(&ev); err != nil {
			return nil, fmt.Errorf("event stream ended early: %w", err)
		}
		if ev.Type == EventStatus && ev.Status != nil {
			return ev.Status, nil
		}
		onEvent(ev)
	}
}

func (c *Client) getJSON(ctx context.Context, path string, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(body))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) postJSON(ctx context.Context, path string, body interface{}, out interface{}) error {
	resp, err := c.post(ctx, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// post sends body as JSON and returns the response if it is 200 OK.
func (c *Client) post(ctx context.Context, path string, body interface{}) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(body))
	}
	return resp, nil
}
