// Package server implements the local loopback HTTP and WebSocket communication server
// for browser extension integration and desktop download handover according to ADR-0005.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"sheep-get/internal/atomicfile"
	"sheep-get/internal/protocol"
	"sheep-get/internal/version"
)

// Status represents the runtime status of the loopback HTTP and WebSocket server.
type Status struct {
	Running        bool   `json:"running"`
	Port           int    `json:"port"`
	ConnectedCount int    `json:"connectedCount"`
	Error          string `json:"error,omitempty"`
}

// DownloadHandler is implemented by the desktop app to accept handover requests.
type DownloadHandler interface {
	HandleHandover(ctx context.Context, req *HandoverRequest) (*HandoverResponse, error)
	// HandleHLSVariants 读取一份清单的可选清晰度，供扩展悬浮条在交接前弹菜单。
	HandleHLSVariants(ctx context.Context, req *HLSVariantsRequest) (*HLSVariantsResponse, error)
	// HandleMediaProbe 为扩展面板探测一条链接的展示信息（时长与大小）。
	HandleMediaProbe(ctx context.Context, req *MediaProbeRequest) (*MediaProbeResponse, error)
	// HandleCreateTask 直接创建并启动下载任务，跳过文件信息确认窗口。
	HandleCreateTask(ctx context.Context, req *CreateTaskRequest) (*CreateTaskResponse, error)
}

// ConfigProvider is implemented by the settings service to provide current takeover config sync data.
type ConfigProvider interface {
	GetTakeoverSync() TakeoverConfigSync
}

// Server provides the local loopback HTTP and WebSocket interface for browser extensions.
type Server struct {
	sessionPath    string
	handler        DownloadHandler
	configProvider ConfigProvider

	targetPort   int
	listener     net.Listener
	httpServer   *http.Server
	port         int
	sessionToken string
	startedAt    int64
	apiKey       string
	lastErr      string

	mu             sync.RWMutex
	clients        map[*websocket.Conn]struct{}
	configVersion  atomic.Int64
	onStatusChange func(Status)
	statusCh       chan Status
	closed         bool
	openAPIPort    int
	openAPIBody    []byte
}

const maxRequestBodyBytes = 1 << 20 // 1 MiB

// NewServer creates an unstarted local loopback server instance.
func NewServer(sessionPath string, handler DownloadHandler, configProvider ConfigProvider) *Server {
	s := &Server{
		sessionPath:    sessionPath,
		handler:        handler,
		configProvider: configProvider,
		clients:        make(map[*websocket.Conn]struct{}),
		statusCh:       make(chan Status, 64),
	}
	s.configVersion.Store(time.Now().Unix())
	go s.statusWorker()
	return s
}

// SetTargetPort sets the desired listening port before start or restart.
func (s *Server) SetTargetPort(port int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.targetPort = port
}

// SetAPIKey sets the configured static API key for external clients or LLM agents.
func (s *Server) SetAPIKey(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apiKey = strings.TrimSpace(key)
}

// SetOnStatusChange configures a callback invoked whenever server status or connected client count changes.
func (s *Server) SetOnStatusChange(fn func(Status)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onStatusChange = fn
}

// Status returns a snapshot of the current loopback server status.
func (s *Server) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Status{
		Running:        s.listener != nil,
		Port:           s.port,
		ConnectedCount: len(s.clients),
		Error:          s.lastErr,
	}
}

func (s *Server) statusWorker() {
	for st := range s.statusCh {
		s.mu.RLock()
		fn := s.onStatusChange
		s.mu.RUnlock()
		if fn != nil {
			fn(st)
		}
	}
}

func (s *Server) notifyStatusChangeLocked() {
	if s.closed {
		return
	}
	st := Status{
		Running:        s.listener != nil,
		Port:           s.port,
		ConnectedCount: len(s.clients),
		Error:          s.lastErr,
	}
	select {
	case s.statusCh <- st:
	default:
		select {
		case <-s.statusCh:
		default:
		}
		select {
		case s.statusCh <- st:
		default:
		}
	}
}

// Start binds to the configured or ephemeral loopback port, writes session metadata, and starts serving.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startLocked()
}

func listenWithAutoIncrement(basePort int) (net.Listener, int, error) {
	if basePort <= 0 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, 0, err
		}
		return ln, ln.Addr().(*net.TCPAddr).Port, nil
	}

	var lastErr error
	maxPort := basePort + protocol.PortFallbackSpan
	if maxPort > 65535 {
		maxPort = 65535
	}

	for p := basePort; p <= maxPort; p++ {
		addr := fmt.Sprintf("127.0.0.1:%d", p)
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			return ln, p, nil
		}
		lastErr = err
	}
	return nil, 0, fmt.Errorf("failed to bind loopback server on ports %d-%d: %w", basePort, maxPort, lastErr)
}

// Restart safely restarts listening on newPort (with auto-increment fallback if occupied)
// without dropping the existing server if all candidate ports are occupied.
func (s *Server) Restart(newPort int) error {
	s.mu.Lock()
	targetPort := s.targetPort
	if newPort > 0 {
		targetPort = newPort
	}
	s.mu.Unlock()

	newLn, actualPort, err := listenWithAutoIncrement(targetPort)
	if err != nil {
		s.mu.Lock()
		s.lastErr = err.Error()
		s.notifyStatusChangeLocked()
		s.mu.Unlock()
		return err
	}

	// If the listening port changed and we have connected clients,
	// snapshot clients under lock and notify them outside s.mu before stopping the old server.
	var migrateConns []*websocket.Conn
	s.mu.RLock()
	if s.port != actualPort && len(s.clients) > 0 {
		migrateConns = make([]*websocket.Conn, 0, len(s.clients))
		for conn := range s.clients {
			migrateConns = append(migrateConns, conn)
		}
	}
	s.mu.RUnlock()

	if len(migrateConns) > 0 {
		migrationMsg := EventMessage{
			Event: protocol.EventServerMigrated,
			Data: map[string]any{
				"port": actualPort,
			},
		}
		for _, conn := range migrateConns {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			_ = wsjson.Write(ctx, conn, migrationMsg)
			cancel()
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Detach old server under lock, then shut it down outside s.mu to prevent lock inversion
	// with in-flight handlers (authMiddleware / handleDiscover / handleEvents defer).
	s.mu.Lock()
	detached := s.detachLocked(false)
	s.mu.Unlock()
	detached.shutdown()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.targetPort = targetPort
	return s.startWithListenerLocked(newLn)
}

func (s *Server) startLocked() error {
	ln, _, err := listenWithAutoIncrement(s.targetPort)
	if err != nil {
		s.lastErr = err.Error()
		s.notifyStatusChangeLocked()
		return err
	}
	return s.startWithListenerLocked(ln)
}

type detachedServer struct {
	clients     []*websocket.Conn
	httpServer  *http.Server
	listener    net.Listener
	sessionPath string
}

func (d detachedServer) shutdown() {
	for _, conn := range d.clients {
		_ = conn.Close(websocket.StatusNormalClosure, "server shutting down")
	}
	if d.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = d.httpServer.Shutdown(ctx)
		cancel()
	}
	if d.listener != nil {
		_ = d.listener.Close()
	}
	if d.sessionPath != "" {
		_ = os.Remove(d.sessionPath)
	}
}

func (s *Server) detachLocked(removeSession bool) detachedServer {
	var clients []*websocket.Conn
	if len(s.clients) > 0 {
		clients = make([]*websocket.Conn, 0, len(s.clients))
		for conn := range s.clients {
			clients = append(clients, conn)
			delete(s.clients, conn)
		}
	}
	d := detachedServer{
		clients:    clients,
		httpServer: s.httpServer,
		listener:   s.listener,
	}
	if removeSession {
		d.sessionPath = s.sessionPath
	}
	s.httpServer = nil
	s.listener = nil
	s.notifyStatusChangeLocked()
	return d
}

// Stop gracefully terminates all active connections, closes the server, and deletes the session file.
func (s *Server) Stop() error {
	s.mu.Lock()
	detached := s.detachLocked(true)
	s.mu.Unlock()
	detached.shutdown()
	return nil
}

// Close permanently shuts down the server and terminates its background status worker goroutine.
func (s *Server) Close() error {
	_ = s.Stop()
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.statusCh)
	}
	s.mu.Unlock()
	return nil
}

func (s *Server) startWithListenerLocked(ln net.Listener) error {
	port := ln.Addr().(*net.TCPAddr).Port
	// Generate secure random token (32 bytes = 64 hex characters)
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		_ = ln.Close()
		return fmt.Errorf("failed to generate secure session token: %w", err)
	}
	sessionToken := hex.EncodeToString(tokenBytes)
	startedAt := time.Now().Unix()

	// Write session.json atomically before marking listener active
	meta := SessionMetadata{
		Port:         port,
		SessionToken: sessionToken,
		PID:          os.Getpid(),
		StartedAt:    startedAt,
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("failed to marshal session metadata: %w", err)
	}
	if err := atomicfile.Write(s.sessionPath, metaBytes, 0600, false); err != nil {
		_ = ln.Close()
		return fmt.Errorf("failed to write session file: %w", err)
	}

	s.listener = ln
	s.port = port
	s.sessionToken = sessionToken
	s.startedAt = startedAt

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+protocol.PathDiscover, s.handleDiscover)
	mux.HandleFunc("OPTIONS "+protocol.PathDiscover, s.handleDiscover)
	mux.HandleFunc("POST "+protocol.PathDiscover, s.handleDiscover)
	mux.HandleFunc("GET "+protocol.PathPing, s.authMiddleware(s.handlePing))
	mux.HandleFunc("GET "+protocol.PathTakeoverConfig, s.authMiddleware(s.handleTakeoverConfig))
	mux.HandleFunc("HEAD "+protocol.PathTakeoverConfig, s.authMiddleware(s.handleTakeoverConfig))
	mux.HandleFunc("POST "+protocol.PathHandover, s.authMiddleware(s.handleHandover))
	mux.HandleFunc("POST "+protocol.PathHLSVariants, s.authMiddleware(s.handleHLSVariants))
	mux.HandleFunc("POST "+protocol.PathMediaProbe, s.authMiddleware(s.handleMediaProbe))
	mux.HandleFunc("GET "+protocol.PathEvents, s.handleEvents)
	mux.HandleFunc("GET "+protocol.PathOpenAPISpec, s.handleOpenAPISpec)
	mux.HandleFunc("POST "+protocol.PathTasks, s.authMiddleware(s.handleCreateTask))
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	s.httpServer = srv

	go func() {
		_ = srv.Serve(ln)
	}()

	s.lastErr = ""
	s.notifyStatusChangeLocked()
	return nil
}

// Port returns the active bound port.
func (s *Server) Port() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.port
}

// SessionToken returns the active session token.
func (s *Server) SessionToken() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessionToken
}

// BroadcastTakeoverConfig increments the configuration version and broadcasts it to connected clients.
func (s *Server) BroadcastTakeoverConfig(syncData TakeoverConfigSync) {
	newVersion := time.Now().Unix()
	s.configVersion.Store(newVersion)
	syncData.Version = newVersion

	msg := EventMessage{
		Event: protocol.EventTakeoverConfigUpdated,
		Data:  syncData,
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	for conn := range s.clients {
		go func(c *websocket.Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = wsjson.Write(ctx, c, msg)
		}(conn)
	}
}

func (s *Server) isAuthorized(token string) bool {
	if token == "" {
		return false
	}
	s.mu.RLock()
	currentToken := s.sessionToken
	apiKey := s.apiKey
	s.mu.RUnlock()
	return token == currentToken || (apiKey != "" && token == apiKey)
}

func (s *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthorized(r.Header.Get(protocol.HeaderToken)) {
			w.Header().Set("Content-Type", "application/json")
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleDiscover(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if strings.HasPrefix(origin, "http://") || strings.HasPrefix(origin, "https://") {
		http.Error(w, `{"error":"forbidden web origin"}`, http.StatusForbidden)
		return
	}
	if origin != "" && origin != protocol.ExtensionOrigin {
		http.Error(w, `{"error":"forbidden origin"}`, http.StatusForbidden)
		return
	}

	w.Header().Set("Access-Control-Allow-Origin", protocol.ExtensionOrigin)
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, "+protocol.HeaderToken)
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	s.mu.RLock()
	resp := map[string]any{
		"status":       "ok",
		"version":      version.Version,
		"port":         s.port,
		"sessionToken": s.sessionToken,
		"startedAt":    s.startedAt,
	}
	s.mu.RUnlock()
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if strings.HasPrefix(origin, "http://") || strings.HasPrefix(origin, "https://") {
		http.Error(w, `{"error":"forbidden web origin"}`, http.StatusForbidden)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	port := s.Port()
	s.mu.RLock()
	if s.openAPIPort == port && len(s.openAPIBody) > 0 {
		cached := s.openAPIBody
		s.mu.RUnlock()
		_, _ = w.Write(cached)
		return
	}
	s.mu.RUnlock()

	spec := map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "SheepGet Desktop API",
			"version":     version.Version,
			"description": "Local HTTP loopback API for SheepGet download manager. External tools and LLM agents can trigger direct downloads.",
		},
		"servers": []map[string]any{
			{
				"url":         fmt.Sprintf("http://127.0.0.1:%d", port),
				"description": "Local active server",
			},
		},
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"ApiKeyAuth": map[string]any{
					"type":        "apiKey",
					"in":          "header",
					"name":        protocol.HeaderToken,
					"description": "Session token from /api/v1/discover or static API Key configured in Settings.",
				},
			},
		},
		"security": []map[string]any{
			{"ApiKeyAuth": []any{}},
		},
		"paths": map[string]any{
			protocol.PathDiscover: map[string]any{
				"get": map[string]any{
					"summary":     "Discover active loopback server and session token",
					"description": "Returns active port, version, and session token. Web origins (http/https) are strictly rejected.",
					"security":    []any{},
					"responses": map[string]any{
						"200": map[string]any{
							"description": "Active session metadata",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"status":       map[string]any{"type": "string", "example": "ok"},
											"version":      map[string]any{"type": "string"},
											"port":         map[string]any{"type": "integer"},
											"sessionToken": map[string]any{"type": "string"},
											"startedAt":    map[string]any{"type": "integer"},
										},
									},
								},
							},
						},
					},
				},
			},
			protocol.PathTasks: map[string]any{
				"post": map[string]any{
					"summary":     "Create and start a direct download task, or register a zip bundle member",
					"description": "Directly triggers a download without prompting the FileInfo window. Displays progress window if enabled. When zipId is present the file is registered into a single zip aggregation task instead: no per-file task is created, and the batch starts downloading only after a member is sent with zipFinal=true. The batch boundary is the user usage scenario, not the download source: model weights from HuggingFace, a runtime from a GitHub release, and a vendor CDN file can share one zipId, and an already-zipped dependency can be nested inside the outer zip. Do not split the same model/app into multiple zip tasks unless the user explicitly asks for separate archives.",
					"requestBody": map[string]any{
						"required": true,
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type":     "object",
									"required": []string{"url"},
									"properties": map[string]any{
										"url": map[string]any{
											"type":        "string",
											"description": "The URL to download (HTTP/HTTPS or HLS m3u8 playlist).",
										},
										"filename": map[string]any{
											"type":        "string",
											"description": "Optional custom filename.",
										},
										"directory": map[string]any{
											"type":        "string",
											"description": "Optional custom download directory.",
										},
										"headers": map[string]any{
											"type":                 "object",
											"additionalProperties": map[string]any{"type": "string"},
											"description":          "Optional custom HTTP headers (Cookie, Referer, etc.).",
										},
										"zipId": map[string]any{
											"type":        "string",
											"description": "Aggregate this file into one zip task. Omit for a normal download. Reuse the same id for every file in the batch.",
										},
										"zipName": map[string]any{
											"type":        "string",
											"description": "Final zip filename (a .zip suffix is added when missing). Set it on the first member (defaults to <zipId>.zip); later members must match it.",
										},
										"zipPath": map[string]any{
											"type":        "string",
											"description": "Path of this file inside the zip (forward slashes). Defaults to the member filename. Parent directories are implied.",
										},
										"zipFinal": map[string]any{
											"type":        "boolean",
											"description": "Set to true only on the last member. It seals the batch and starts the download; further members with the same zipId are rejected.",
										},
										"showProgressWindow": map[string]any{
											"type":        "boolean",
											"description": "Per-request override of the auto-show progress window setting. Omit to follow the Settings Center.",
										},
										"keepCompletedInfo": map[string]any{
											"type":        "boolean",
											"description": "Per-request override of the keep completed info setting. Omit to follow the Settings Center.",
										},
										"focusProgressWindowOnComplete": map[string]any{
											"type":        "boolean",
											"description": "Per-request override of the focus progress window on completion setting. false makes this download silent: no window is raised when it finishes. Omit to follow the Settings Center.",
										},
									},
								},
							},
						},
					},
					"responses": map[string]any{
						"201": map[string]any{
							"description": "Download task created and started, or zip member registered. Zip responses carry zipTaskId plus zip/member summaries and an empty taskId.",
						},
						"409": map[string]any{
							"description": "Zip batch conflict: already sealed, name/directory mismatch, or duplicate member path.",
						},
						"400": map[string]any{
							"description": "Invalid input or unsupported URL scheme",
						},
						"401": map[string]any{
							"description": "Unauthorized (missing or invalid token)",
						},
					},
				},
			},
		},
	}

	if body, err := json.Marshal(spec); err == nil {
		s.mu.Lock()
		s.openAPIPort = port
		s.openAPIBody = body
		s.mu.Unlock()
		_, _ = w.Write(body)
	}
}

// pingPayload answers liveness probes. The version is read once from internal/version
// so the desktop reports the same version it ships with.
var pingPayload = []byte(`{"status":"ok","version":"` + version.Version + `"}`)

func (s *Server) handlePing(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pingPayload)
}
func (s *Server) handleTakeoverConfig(w http.ResponseWriter, r *http.Request) {
	ver := s.configVersion.Load()
	eTag := fmt.Sprintf(`"%d"`, ver)
	w.Header().Set("ETag", eTag)
	w.Header().Set(protocol.HeaderConfigVersion, fmt.Sprintf("%d", ver))
	w.Header().Set("Content-Type", "application/json")

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	var syncData TakeoverConfigSync
	if s.configProvider != nil {
		syncData = s.configProvider.GetTakeoverSync()
	}
	syncData.Version = ver

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(syncData)
}

func (s *Server) handleHandover(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req HandoverRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(HandoverResponse{
			Accepted: false,
			Reason:   "invalid JSON payload",
		})
		return
	}

	// Validate URL
	parsedURL, err := url.Parse(req.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(HandoverResponse{
			Accepted: false,
			Reason:   "invalid URL scheme (only http/https supported)",
		})
		return
	}

	if s.handler == nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(HandoverResponse{
			Accepted: false,
			Reason:   "handler not configured",
		})
		return
	}

	resp, err := s.handler.HandleHandover(r.Context(), &req)
	if err != nil {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(HandoverResponse{
			Accepted: false,
			Reason:   err.Error(),
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleHLSVariants(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req HLSVariantsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid JSON payload"}`))
		return
	}
	if s.handler == nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"handler not configured"}`))
		return
	}

	resp, err := s.handler.HandleHLSVariants(r.Context(), &req)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleMediaProbe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req MediaProbeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid JSON payload"}`))
		return
	}
	if s.handler == nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"handler not configured"}`))
		return
	}

	resp, err := s.handler.HandleMediaProbe(r.Context(), &req)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req CreateTaskRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON payload"})
		return
	}

	parsedURL, err := url.Parse(req.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid URL scheme (only http/https supported)"})
		return
	}

	if s.handler == nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "handler not configured"})
		return
	}

	resp, err := s.handler.HandleCreateTask(r.Context(), &req)
	if err != nil {
		status := http.StatusBadRequest
		var coded interface{ HTTPStatus() int }
		if errors.As(err, &coded) {
			status = coded.HTTPStatus()
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get(protocol.QueryParamToken)
	if token == "" {
		token = r.Header.Get(protocol.HeaderToken)
	}
	if !s.isAuthorized(token) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"*"},
	})
	if err != nil {
		return
	}

	s.mu.Lock()
	s.clients[conn] = struct{}{}
	s.notifyStatusChangeLocked()
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.clients, conn)
		s.notifyStatusChangeLocked()
		s.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	// Hold the connection open until client disconnects or an error occurs
	ctx := r.Context()
	for {
		_, _, err := conn.Read(ctx)
		if err != nil {
			var closeErr websocket.CloseError
			if errors.As(err, &closeErr) || errors.Is(err, context.Canceled) {
				return
			}
			return
		}
	}
}
