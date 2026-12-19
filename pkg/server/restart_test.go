package server

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// callDaemon runs one request through handle over an in-memory pipe.
func callDaemon(t *testing.T, handle func(net.Conn, Request), req Request) Response {
	t.Helper()
	server, client := net.Pipe()
	go func() {
		handle(server, req)
		_ = server.Close()
	}()
	var resp Response
	sc := bufio.NewScanner(client)
	if !sc.Scan() {
		t.Fatal("no response")
	}
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	return resp
}

func TestRestartWhenIdleWaitsForBusyWorkThenStops(t *testing.T) {
	old := restartPollInterval
	restartPollInterval = 10 * time.Millisecond
	defer func() { restartPollInterval = old }()

	d := NewDaemon("test")
	bin := filepath.Join(t.TempDir(), "ue5")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.builder.mu.Lock()
	d.builder.building = true // an editor build is running
	d.builder.mu.Unlock()

	resp := callDaemon(t, d.handleRestartWhenIdle, Request{ID: "1", Type: ReqRestartWhenIdle,
		RestartWhenIdle: &RestartWhenIdleRequest{BinPath: bin}})
	if !resp.Success || resp.Pong == nil || resp.Pong.Busy == "" {
		t.Fatalf("resp %+v", resp)
	}
	if d.RestartPath() != bin {
		t.Fatalf("restart path %q", d.RestartPath())
	}
	select {
	case <-d.ctx.Done():
		t.Fatal("the daemon must not stop while a build runs")
	case <-time.After(100 * time.Millisecond):
	}
	d.builder.mu.Lock()
	d.builder.building = false
	d.builder.mu.Unlock()
	select {
	case <-d.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the daemon should stop once idle")
	}
	d.wg.Wait()
}

func TestRestartWhenIdleRefusesAMissingBinary(t *testing.T) {
	d := NewDaemon("test")
	resp := callDaemon(t, d.handleRestartWhenIdle, Request{ID: "1", Type: ReqRestartWhenIdle,
		RestartWhenIdle: &RestartWhenIdleRequest{BinPath: filepath.Join(t.TempDir(), "nope")}})
	if resp.Success || d.RestartPath() != "" {
		t.Fatalf("resp %+v path %q", resp, d.RestartPath())
	}
}
