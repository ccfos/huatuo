// Copyright 2025, 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	v1 "github.com/ccfos/huatuo/apis/v1"
	"github.com/ccfos/huatuo/internal/httpserver/response"
	"github.com/ccfos/huatuo/internal/version"

	"github.com/gin-contrib/pprof"
	httpGin "github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	defaultReadHeaderTimeout = 10 * time.Second
	defaultReadTimeout       = 30 * time.Second
	defaultWriteTimeout      = 60 * time.Second
	defaultIdleTimeout       = 120 * time.Second
	defaultMaxHeaderBytes    = 1 << 20
	defaultMaxBodyBytes      = 4 << 20
)

// Config defines the configuration options for the HTTP server.
type Config struct {
	EnablePProf       bool
	RequestRateLimit  *RequestRateLimitConfig
	EnableRetry       bool
	AuthTokens        []string
	AuthUsers         []UserConfig
	PublicPaths       []string
	AdminPaths        []string
	PromReg           *prometheus.Registry
	VersionInfo       *version.Info
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	MaxHeaderBytes    int
	MaxBodyBytes      int64
	ErrorStatusMapper response.HTTPStatusMapper
}

// RequestRateLimitConfig enables per-client rate limiting.
type RequestRateLimitConfig struct {
	RequestsPerSecond int
	Burst             int
}

// ErrServerStopping indicates that the server is already shutting down.
var ErrServerStopping = errors.New("http server is stopping")

type serverState uint8

const (
	serverStateStopped serverState = iota
	serverStateRunning
	serverStateStopping
)

type serveExecution struct {
	httpServer *http.Server
	listener   net.Listener
	done       chan struct{}
	result     error
}

func (e *serveExecution) shutdown(ctx context.Context) error {
	return e.httpServer.Shutdown(ctx)
}

func (e *serveExecution) wait(ctx context.Context) error {
	select {
	case <-e.done:
		return e.result
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Server is an HTTP server instance.
type Server struct {
	engine          *httpGin.Engine
	promRegistry    *prometheus.Registry
	rootGroup       *routerGroup
	mu              sync.Mutex
	state           serverState
	activeExecution *serveExecution
	config          Config
}

// Start binds addr before returning and serves requests in the background.
func (s *Server) Start(addr string) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}

	httpServer := &http.Server{
		Handler:           s.engine.Handler(),
		ReadHeaderTimeout: s.config.ReadHeaderTimeout,
		ReadTimeout:       s.config.ReadTimeout,
		WriteTimeout:      s.config.WriteTimeout,
		IdleTimeout:       s.config.IdleTimeout,
		MaxHeaderBytes:    s.config.MaxHeaderBytes,
	}
	execution := &serveExecution{
		httpServer: httpServer,
		listener:   listener,
		done:       make(chan struct{}),
	}

	s.mu.Lock()
	switch s.state {
	case serverStateStopping:
		s.mu.Unlock()
		_ = listener.Close()
		return ErrServerStopping
	case serverStateRunning:
		s.mu.Unlock()
		_ = listener.Close()
		return errors.New("http server already started")
	}
	s.state = serverStateRunning
	s.activeExecution = execution
	s.mu.Unlock()

	go func() {
		err := execution.httpServer.Serve(execution.listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		execution.result = err
		close(execution.done)
	}()

	return nil
}

// Shutdown stops accepting requests and waits for active connections to drain
// and the serving goroutine to exit. If ctx ends during draining, shutdown
// continues in the background unless Close interrupts the active connections.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.shutdown(ctx, false)
}

// ShutdownOrClose drains active connections, but force-closes them if ctx ends
// before the drain completes. It reports the drain error even if closing succeeds.
func (s *Server) ShutdownOrClose(ctx context.Context) error {
	return s.shutdown(ctx, true)
}

func (s *Server) shutdown(ctx context.Context, forceClose bool) error {
	s.mu.Lock()
	switch s.state {
	case serverStateStopped:
		s.mu.Unlock()
		return nil
	case serverStateStopping:
		s.mu.Unlock()
		return ErrServerStopping
	}
	execution := s.activeExecution
	s.state = serverStateStopping
	s.mu.Unlock()

	shutdownErr := execution.shutdown(ctx)
	drainInterrupted := shutdownErr != nil && ctx.Err() != nil
	if drainInterrupted && forceClose {
		// Close the execution that failed to drain, not a concurrent restart.
		return errors.Join(shutdownErr, s.closeExecution(execution))
	}
	serveResult := execution.wait(ctx)
	if drainInterrupted {
		// Serve can exit before active connections drain. Keep the execution
		// available to Close until the background drain finishes.
		go func() {
			_ = execution.shutdown(context.Background())
			<-execution.done
			s.finishExecution(execution)
		}()
		return errors.Join(shutdownErr, serveResult)
	}

	s.finishExecution(execution)
	return errors.Join(shutdownErr, serveResult)
}

// Close forcefully closes active HTTP connections after graceful draining fails.
func (s *Server) Close() error {
	s.mu.Lock()
	execution := s.activeExecution
	if execution == nil {
		s.mu.Unlock()
		return nil
	}
	s.state = serverStateStopping
	s.mu.Unlock()

	return s.closeExecution(execution)
}

func (s *Server) closeExecution(execution *serveExecution) error {
	closeErr := execution.httpServer.Close()
	<-execution.done
	s.finishExecution(execution)
	return errors.Join(closeErr, execution.result)
}

func (s *Server) finishExecution(execution *serveExecution) {
	s.mu.Lock()
	if s.activeExecution == execution {
		s.activeExecution = nil
		s.state = serverStateStopped
	}
	s.mu.Unlock()
}

// Done is closed when the serving goroutine exits.
func (s *Server) Done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeExecution == nil {
		return nil
	}
	return s.activeExecution.done
}

// Wait returns the serving result or the context error.
func (s *Server) Wait(ctx context.Context) error {
	s.mu.Lock()
	execution := s.activeExecution
	s.mu.Unlock()

	if execution == nil {
		return nil
	}
	return execution.wait(ctx)
}

// NewServer creates a new HTTP server with the given configuration.
func NewServer(cfg *Config) *Server {
	httpGin.SetMode(httpGin.ReleaseMode)

	var effectiveConfig Config
	if cfg != nil {
		effectiveConfig = *cfg
	}
	effectiveConfig.applyDefaults()

	s := &Server{
		engine:       httpGin.New(),
		promRegistry: effectiveConfig.PromReg,
		config:       effectiveConfig,
	}
	// Generated strict handlers pass gin.Context as context.Context. Fallback
	// preserves authentication and cancellation stored on the HTTP request.
	s.engine.ContextWithFallback = true

	s.engine.Use(buildMiddlewareChain(&effectiveConfig)...)
	s.engine.HandleMethodNotAllowed = true
	s.engine.NoRoute(func(ctx *httpGin.Context) {
		writeGinError(ctx, response.ErrRouteNotFound, effectiveConfig.ErrorStatusMapper)
	})
	s.engine.NoMethod(func(ctx *httpGin.Context) {
		writeGinError(ctx, response.ErrMethodNotAllowed, effectiveConfig.ErrorStatusMapper)
	})
	if effectiveConfig.EnablePProf {
		pprof.Register(s.engine)
	}
	s.rootGroup = NewRoot(s.engine, "")
	s.MustRegisterRoutes("", []Route{
		{Method: http.MethodGet, Path: "/metrics", Handler: s.metricsHandler()},
	})
	if effectiveConfig.VersionInfo != nil {
		s.MustRegisterRoutes("", []Route{
			{
				Method:  http.MethodGet,
				Path:    "/version",
				Handler: newVersionHandler(effectiveConfig.VersionInfo),
			},
		})
	}
	return s
}

func (c *Config) applyDefaults() {
	if c.ReadHeaderTimeout <= 0 {
		c.ReadHeaderTimeout = defaultReadHeaderTimeout
	}
	if c.ReadTimeout <= 0 {
		c.ReadTimeout = defaultReadTimeout
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = defaultWriteTimeout
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = defaultIdleTimeout
	}
	if c.MaxHeaderBytes <= 0 {
		c.MaxHeaderBytes = defaultMaxHeaderBytes
	}
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = defaultMaxBodyBytes
	}
	if c.ErrorStatusMapper == nil {
		c.ErrorStatusMapper = v1.HTTPStatusForErrorCode
	}
}

// Group return the cgroup for this httpserver
func (s *Server) Group() *routerGroup {
	return s.rootGroup
}

// MethodAny registers a route for all HTTP methods supported by Gin.
const MethodAny = "*"

// Route defines an HTTP route.
type Route struct {
	Method  string
	Path    string
	Handler ErrHandlerContextFunc
}

func (s *Server) MustRegisterRoutes(subGroup string, routes []Route) {
	g := s.rootGroup

	if subGroup != "" {
		g = s.rootGroup.Group(subGroup)
	}

	for _, route := range routes {
		switch route.Method {
		case "":
			panic(fmt.Sprintf("route %q has no http method", route.Path))
		case MethodAny:
			g.Any(route.Path, route.Handler)
		default:
			g.Handle(route.Method, route.Path, route.Handler)
		}
	}
}
