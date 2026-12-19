package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Benbentwo/ue5/pkg/ci"
	"github.com/charmbracelet/log"
)

// Daemon is the long-running server process that manages editor instances.
type Daemon struct {
	// stoppedBySignal is set when SIGTERM/SIGINT, not a shutdown request, ended the daemon.
	stoppedBySignal atomic.Bool
	socketPath      string
	listener        net.Listener
	socketInfo      os.FileInfo // the socket this daemon created; cleanup removes only that
	manager         *InstanceManager
	state           *StateStore
	agents          *AgentRegistry
	builder         *BuildOrchestrator
	mcpServer       *mcpServerWrapper
	dashboard       *dashboardServer
	ci              *ci.Handler // build service; nil if it failed to load
	restartMu       sync.Mutex
	restartPath     string // set by a restart-when-idle request
	version         string
	startedAt       time.Time
	ctx             context.Context
	cancel          context.CancelFunc
	wg              sync.WaitGroup
}

// NewDaemon creates a new daemon instance.
func NewDaemon(version string) *Daemon {
	ctx, cancel := context.WithCancel(context.Background())

	stateStore := NewStateStore()
	agentRegistry := NewAgentRegistry()
	instanceManager := NewInstanceManager()
	builder := NewBuildOrchestrator(instanceManager, stateStore, agentRegistry)

	return &Daemon{
		socketPath: SocketPath(),
		manager:    instanceManager,
		state:      stateStore,
		agents:     agentRegistry,
		builder:    builder,
		version:    version,
		startedAt:  time.Now(),
		ctx:        ctx,
		cancel:     cancel,
	}
}

// Run starts the daemon, listens for connections, and blocks until shutdown.
func (d *Daemon) Run() error {
	if err := EnsureHomeDir(); err != nil {
		return fmt.Errorf("failed to create home directory: %w", err)
	}

	// Load persisted state
	if err := d.state.Load(); err != nil {
		log.Warn("Failed to load state, starting fresh", "error", err)
	}

	// Truncate the instance discovery registry: a fresh daemon tracks no
	// instances, so any editors from a previous daemon are no longer claimed.
	if err := WriteInstanceRegistry(nil); err != nil {
		log.Warn("Failed to reset instance registry", "error", err)
	}

	// Wire up instance state change notifications
	d.manager.SetStateChangeCallback(func(info InstanceInfo, oldState, newState InstanceState) {
		d.agents.Emit(AgentEvent{
			Type:      "editor_state_changed",
			Timestamp: time.Now(),
			Data: map[string]interface{}{
				"project_path": info.ProjectPath,
				"project_name": info.ProjectName,
				"old_state":    string(oldState),
				"new_state":    string(newState),
				"pid":          info.PID,
				"mcp_port":     info.MCPPort,
			},
		})
		if err := WriteInstanceRegistry(d.manager.ListInstances()); err != nil {
			log.Warn("Failed to write instance registry", "error", err)
		}
	})

	// Remove a stale socket file, but never a live daemon's: a second daemon
	// started while one is busy or restarting used to delete the live one's
	// socket, leaving it serving HTTP while every CLI call reported it down.
	if err := d.cleanupSocket(); err != nil {
		return err
	}

	// Write PID file
	if err := d.writePIDFile(); err != nil {
		return fmt.Errorf("failed to write PID file: %w", err)
	}
	defer d.removePIDFile()

	// Create Unix domain socket listener
	listener, err := net.Listen("unix", d.socketPath)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", d.socketPath, err)
	}
	d.listener = listener
	d.socketInfo, _ = os.Stat(d.socketPath)
	defer d.cleanup()

	// Start MCP SSE server alongside Unix socket
	d.mcpServer = newMCPServer(d)
	d.builder.SetMCPServer(d.mcpServer)
	go func() {
		mcpAddr := MCPAddr()
		if err := d.mcpServer.Start(mcpAddr); err != nil {
			log.Error("MCP server failed", "error", err)
		}
	}()

	// Build service (pkg/ci). Its API is always mounted so the dashboard can
	// say "off" on a laptop; the runner only starts where config enables it.
	d.startCI()

	// Start dashboard web server alongside MCP. Bind first: the dashboard carries
	// the build API, so a daemon without it is half up. Failing here exits
	// non-zero, which a supervisor (a LaunchAgent's KeepAlive) retries, rather
	// than leaving a daemon that answers on the socket but nowhere else.
	d.dashboard = newDashboardServer(d)
	dashAddr := DashboardAddr()
	dashLn, err := net.Listen("tcp", dashAddr)
	if err != nil {
		return fmt.Errorf("dashboard port %s: %w (another ue5 daemon, perhaps one started as another user, may still hold it)", dashAddr, err)
	}
	go func() {
		if err := d.dashboard.Serve(dashLn); err != nil && err != http.ErrServerClosed {
			log.Error("Dashboard server failed", "error", err)
		}
	}()

	// Wire agent event callback to broadcast via MCP and dashboard
	d.agents.SetEventCallback(func(event AgentEvent) {
		if d.mcpServer != nil {
			d.mcpServer.BroadcastEvent(event)
		}
		if d.dashboard != nil {
			d.dashboard.BroadcastEvent(event)
		}
	})

	log.Info("Daemon started", "socket", d.socketPath, "mcp", MCPAddr(), "dashboard", DashboardAddr(), "pid", os.Getpid(), "version", d.version)

	// Handle OS signals for graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		select {
		case sig := <-sigCh:
			log.Info("Received signal, shutting down", "signal", sig)
			d.stoppedBySignal.Store(true)
			d.cancel()
		case <-d.ctx.Done():
		}
	}()

	// Accept connections
	go d.acceptLoop()

	// Block until context is cancelled
	<-d.ctx.Done()

	log.Info("Shutting down daemon")
	d.shutdown()
	if d.stoppedBySignal.Load() {
		return ErrStoppedBySignal
	}
	return nil
}

// ErrStoppedBySignal means a signal (a kill, not 'ue5 server stop') ended the
// daemon. It exits non-zero for it, so a supervisor that restarts only after a
// failure (a LaunchAgent's KeepAlive SuccessfulExit=false) brings it back,
// while 'ue5 server stop' still stops it for good.
var ErrStoppedBySignal = errors.New("stopped by a signal")

// acceptLoop accepts incoming connections and handles them in goroutines.
func (d *Daemon) acceptLoop() {
	for {
		conn, err := d.listener.Accept()
		if err != nil {
			select {
			case <-d.ctx.Done():
				return
			default:
				log.Error("Failed to accept connection", "error", err)
				continue
			}
		}

		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.handleConnection(conn)
		}()
	}
}

// handleConnection reads a request from the connection and dispatches it.
func (d *Daemon) handleConnection(conn net.Conn) {
	defer conn.Close() //nolint:errcheck

	// Set a read deadline to prevent hung connections
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))

	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			log.Error("Failed to read request", "error", err)
		}
		return
	}

	var req Request
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		d.sendError(conn, "", fmt.Sprintf("invalid request: %v", err))
		return
	}

	log.Debug("Received request", "type", req.Type, "id", req.ID)

	switch req.Type {
	case ReqPing:
		d.handlePing(conn, req)
	case ReqShutdown:
		d.handleShutdown(conn, req)
	case ReqStartEditor:
		d.handleStartEditor(conn, req)
	case ReqStopEditor:
		d.handleStopEditor(conn, req)
	case ReqListInstances:
		d.handleListInstances(conn, req)
	case ReqGetLogs:
		d.handleGetLogs(conn, req)
	case ReqStreamLogs:
		d.handleStreamLogs(conn, req)
	case ReqRebuild:
		d.handleRebuild(conn, req)
	case ReqGetBuildInfo:
		d.handleGetBuildInfo(conn, req)
	case ReqRegisterAgent:
		d.handleRegisterAgent(conn, req)
	case ReqUnregisterAgent:
		d.handleUnregisterAgent(conn, req)
	case ReqListAgents:
		d.handleListAgents(conn, req)
	case ReqRestartWhenIdle:
		d.handleRestartWhenIdle(conn, req)
	default:
		d.sendError(conn, req.ID, fmt.Sprintf("unknown request type: %s", req.Type))
	}
}

func (d *Daemon) handlePing(conn net.Conn, req Request) {
	uptime := time.Since(d.startedAt).Round(time.Second)
	d.sendResponse(conn, Response{
		ID:      req.ID,
		Success: true,
		Pong: &PongResponse{
			Version:        d.version,
			Uptime:         uptime.String(),
			Instances:      d.manager.Count(),
			Busy:           d.busy(),
			RestartPending: d.RestartPath(),
		},
	})
}

func (d *Daemon) handleShutdown(conn net.Conn, req Request) {
	d.sendResponse(conn, Response{
		ID:      req.ID,
		Success: true,
	})
	// Trigger shutdown after responding
	d.cancel()
}

func (d *Daemon) handleStartEditor(conn net.Conn, req Request) {
	if req.StartEditor == nil {
		d.sendError(conn, req.ID, "start_editor field is required")
		return
	}

	// Key instances by the canonical .uproject path so the same project can't
	// get a second editor just because it was named differently.
	projectPath, err := resolveUprojectPath(req.StartEditor.ProjectPath)
	if err != nil {
		d.sendError(conn, req.ID, err.Error())
		return
	}
	startReq := *req.StartEditor
	startReq.ProjectPath = projectPath

	info, err := d.manager.StartEditor(&startReq)
	if err != nil {
		d.sendError(conn, req.ID, err.Error())
		return
	}

	d.sendResponse(conn, Response{
		ID:       req.ID,
		Success:  true,
		Instance: info,
	})
}

func (d *Daemon) handleStopEditor(conn net.Conn, req Request) {
	if req.StopEditor == nil {
		d.sendError(conn, req.ID, "stop_editor field is required")
		return
	}

	// Normalize like the MCP handler: accept a directory or nested path,
	// not just the exact absolute .uproject the instance map is keyed by.
	projectPath, err := resolveUprojectPath(req.StopEditor.ProjectPath)
	if err != nil {
		d.sendError(conn, req.ID, err.Error())
		return
	}

	info, err := d.manager.StopEditor(projectPath, req.StopEditor.Force)
	if err != nil {
		d.sendError(conn, req.ID, err.Error())
		return
	}

	d.sendResponse(conn, Response{
		ID:       req.ID,
		Success:  true,
		Instance: info,
	})
}

func (d *Daemon) handleListInstances(conn net.Conn, req Request) {
	instances := d.manager.ListInstances()
	d.sendResponse(conn, Response{
		ID:        req.ID,
		Success:   true,
		Instances: instances,
	})
}

func (d *Daemon) handleGetLogs(conn net.Conn, req Request) {
	if req.GetLogs == nil {
		d.sendError(conn, req.ID, "get_logs field is required")
		return
	}

	result, err := d.manager.GetLogs(req.GetLogs)
	if err != nil {
		d.sendError(conn, req.ID, err.Error())
		return
	}

	d.sendResponse(conn, Response{
		ID:      req.ID,
		Success: true,
		Logs:    result,
	})
}

func (d *Daemon) handleStreamLogs(conn net.Conn, req Request) {
	if req.StreamLogs == nil {
		d.sendError(conn, req.ID, "stream_logs field is required")
		return
	}

	ch, err := d.manager.StreamLogs(req.StreamLogs)
	if err != nil {
		d.sendError(conn, req.ID, err.Error())
		return
	}

	// Remove all deadlines for streaming (both read and write)
	_ = conn.SetDeadline(time.Time{})

	encoder := json.NewEncoder(conn)
	for line := range ch {
		resp := Response{
			ID:      req.ID,
			Success: true,
			LogLine: &line,
		}
		if err := encoder.Encode(resp); err != nil {
			// Client disconnected
			return
		}
	}
}

func (d *Daemon) handleRebuild(conn net.Conn, req Request) {
	if req.Rebuild == nil {
		d.sendError(conn, req.ID, "rebuild field is required")
		return
	}

	// Update agent last-seen if agent ID is provided
	if req.Rebuild.AgentID != "" {
		d.agents.UpdateLastSeen(req.Rebuild.AgentID)
	}

	record, err := d.builder.RequestRebuild(d.ctx, req.Rebuild)
	if err != nil {
		d.sendError(conn, req.ID, err.Error())
		return
	}

	d.sendResponse(conn, Response{
		ID:      req.ID,
		Success: true,
		Build:   record,
	})
}

func (d *Daemon) handleGetBuildInfo(conn net.Conn, req Request) {
	d.sendResponse(conn, Response{
		ID:      req.ID,
		Success: true,
		BuildInfo: &BuildInfoResponse{
			CurrentBuild:        d.state.GetCurrentBuild(),
			AccumulatedFeatures: d.state.GetAccumulatedFeatures(),
			TotalBuilds:         d.state.TotalBuilds(),
			RecentBuilds:        d.state.GetBuildHistory(10),
		},
	})
}

func (d *Daemon) handleRegisterAgent(conn net.Conn, req Request) {
	if req.RegisterAgent == nil {
		d.sendError(conn, req.ID, "register_agent field is required")
		return
	}

	info := AgentInfo{
		ID:          req.RegisterAgent.ID,
		Name:        req.RegisterAgent.Name,
		Description: req.RegisterAgent.Description,
	}
	if err := d.agents.Register(info); err != nil {
		d.sendError(conn, req.ID, err.Error())
		return
	}

	// Persist agent list to state
	d.state.SetActiveAgents(d.agents.List())
	_ = d.state.Save()

	agentCopy, _ := d.agents.Get(info.ID)
	d.sendResponse(conn, Response{
		ID:      req.ID,
		Success: true,
		Agent:   agentCopy,
	})
}

func (d *Daemon) handleUnregisterAgent(conn net.Conn, req Request) {
	if req.UnregisterAgent == nil {
		d.sendError(conn, req.ID, "unregister_agent field is required")
		return
	}

	if err := d.agents.Unregister(req.UnregisterAgent.ID); err != nil {
		d.sendError(conn, req.ID, err.Error())
		return
	}

	// Persist agent list to state
	d.state.SetActiveAgents(d.agents.List())
	_ = d.state.Save()

	d.sendResponse(conn, Response{
		ID:      req.ID,
		Success: true,
	})
}

func (d *Daemon) handleListAgents(conn net.Conn, req Request) {
	d.sendResponse(conn, Response{
		ID:      req.ID,
		Success: true,
		Agents:  d.agents.List(),
	})
}

func (d *Daemon) sendResponse(conn net.Conn, resp Response) {
	data, err := json.Marshal(resp)
	if err != nil {
		log.Error("Failed to marshal response", "error", err)
		return
	}
	data = append(data, '\n')
	_, _ = conn.Write(data)
}

func (d *Daemon) sendError(conn net.Conn, id string, msg string) {
	d.sendResponse(conn, Response{
		ID:      id,
		Success: false,
		Error:   msg,
	})
}

func (d *Daemon) shutdown() {
	// Stop MCP server
	if d.mcpServer != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := d.mcpServer.Shutdown(shutdownCtx); err != nil {
			log.Error("Failed to shutdown MCP server", "error", err)
		}
	}

	// Stop dashboard server
	if d.dashboard != nil {
		dashCtx, dashCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dashCancel()
		if err := d.dashboard.Shutdown(dashCtx); err != nil {
			log.Error("Failed to shutdown dashboard server", "error", err)
		}
	}

	// Stop all running editor instances
	d.manager.StopAll()

	// Leave an empty registry behind — a cleanly stopped daemon claims nothing.
	if err := WriteInstanceRegistry(nil); err != nil {
		log.Warn("Failed to clear instance registry", "error", err)
	}

	// Close the listener to stop accepting new connections
	if d.listener != nil {
		_ = d.listener.Close()
	}

	// Wait for in-flight connections to finish
	d.wg.Wait()
}

// cleanup removes the socket only while it is still the one this daemon
// created: a newer daemon may already own the path.
func (d *Daemon) cleanup() {
	if d.socketInfo == nil {
		return
	}
	if cur, err := os.Stat(d.socketPath); err == nil && os.SameFile(cur, d.socketInfo) {
		_ = os.Remove(d.socketPath)
	}
}

func (d *Daemon) writePIDFile() error {
	data := []byte(fmt.Sprintf("%d", os.Getpid()))
	err := os.WriteFile(DaemonPIDFile(), data, 0644)
	if err != nil && errors.Is(err, fs.ErrPermission) {
		// A stale file another user left (a daemon once run with sudo). The socket
		// check has already shown no daemon is live, and ~/.ue5 is ours, so the
		// file can be replaced even though it cannot be written in place.
		if rerr := os.Remove(DaemonPIDFile()); rerr == nil {
			err = os.WriteFile(DaemonPIDFile(), data, 0644)
		}
	}
	return err
}

// removePIDFile removes the PID file only while it still names this process.
func (d *Daemon) removePIDFile() {
	if b, err := os.ReadFile(DaemonPIDFile()); err == nil && strings.TrimSpace(string(b)) == fmt.Sprintf("%d", os.Getpid()) {
		_ = os.Remove(DaemonPIDFile())
	}
}

// ErrDaemonRunning means another daemon already answers on the socket.
var ErrDaemonRunning = errors.New("another ue5 daemon is already running")

func (d *Daemon) cleanupSocket() error {
	if _, err := os.Stat(d.socketPath); err == nil {
		if conn, derr := net.DialTimeout("unix", d.socketPath, time.Second); derr == nil {
			_ = conn.Close()
			return fmt.Errorf("%w (socket %s accepts connections)", ErrDaemonRunning, d.socketPath)
		}
		return os.Remove(d.socketPath)
	}
	return nil
}

// startCI loads ~/.ue5/ci and, when enabled, starts the build lane.
func (d *Daemon) startCI() {
	cfg, err := ci.LoadConfig(HomeDir())
	if err != nil {
		log.Error("CI config unreadable; build service off", "error", err)
		return
	}
	svc, err := ci.NewService(HomeDir(), cfg)
	if err != nil {
		log.Error("CI queue unreadable; build service off", "error", err)
		return
	}
	svc.Logf = func(format string, args ...any) { log.Info(fmt.Sprintf(format, args...)) }
	token, err := ci.DispatchTokenAt(ci.TokenPath(HomeDir(), cfg.TokenFile))
	if err != nil {
		log.Error("CI dispatch token unavailable; dispatch disabled", "error", err)
	}
	d.ci = &ci.Handler{Service: svc, Token: token}
	if !cfg.Enabled {
		return
	}
	log.Info("CI build service enabled", "box", cfg.Box, "work_root", cfg.WorkRoot, "reporting", svc.Reporter.PAT != "")
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		svc.Run(d.ctx)
	}()
}

// busy describes work a daemon restart would interrupt, or "" when idle.
func (d *Daemon) busy() string {
	if d.ci != nil && d.ci.Service != nil {
		if j := d.ci.Service.Running(); j != nil {
			return fmt.Sprintf("CI job %s (%s %s %s)", j.ID, j.Game, j.Kind, j.Platform)
		}
	}
	if d.builder != nil && d.builder.IsBuilding() {
		return "an editor build"
	}
	return ""
}

// RestartPath is the binary to restart on after Run returns, or "" when the
// daemon was simply stopped.
func (d *Daemon) RestartPath() string {
	d.restartMu.Lock()
	defer d.restartMu.Unlock()
	return d.restartPath
}

// restartPollInterval is how often a draining daemon checks for idle.
var restartPollInterval = 5 * time.Second

// handleRestartWhenIdle drains the daemon: the build service starts no new
// job, and once nothing is running the daemon shuts down so the caller of Run
// can start the new binary (see Relaunch). Queued CI jobs are on disk and the
// new daemon picks them up; the running job is never interrupted.
func (d *Daemon) handleRestartWhenIdle(conn net.Conn, req Request) {
	if req.RestartWhenIdle == nil || req.RestartWhenIdle.BinPath == "" {
		d.sendError(conn, req.ID, "restart_when_idle.bin_path is required")
		return
	}
	if fi, err := os.Stat(req.RestartWhenIdle.BinPath); err != nil || fi.IsDir() {
		d.sendError(conn, req.ID, fmt.Sprintf("no binary at %s", req.RestartWhenIdle.BinPath))
		return
	}
	d.restartMu.Lock()
	first := d.restartPath == ""
	d.restartPath = req.RestartWhenIdle.BinPath
	d.restartMu.Unlock()
	if d.ci != nil && d.ci.Service != nil {
		d.ci.Service.SetDraining(true)
	}
	busy := d.busy()
	log.Info("Restart requested once idle", "binary", req.RestartWhenIdle.BinPath, "busy", busy)
	d.sendResponse(conn, Response{ID: req.ID, Success: true, Pong: &PongResponse{
		Version: d.version, Busy: busy, RestartPending: req.RestartWhenIdle.BinPath,
	}})
	if first {
		d.wg.Add(1)
		go d.restartWhenIdle()
	}
}

func (d *Daemon) restartWhenIdle() {
	defer d.wg.Done()
	t := time.NewTicker(restartPollInterval)
	defer t.Stop()
	for {
		if d.busy() == "" {
			log.Info("Idle; restarting on the new binary", "binary", d.RestartPath())
			d.cancel()
			return
		}
		select {
		case <-d.ctx.Done():
			return
		case <-t.C:
		}
	}
}
