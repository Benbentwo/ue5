//go:build !windows

package ci

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestService builds a service whose "sync" writes the given recipe into
// the game checkout, so the runner can be driven end to end without git.
func newTestService(t *testing.T, recipe string) *Service {
	t.Helper()
	home := t.TempDir()
	root := t.TempDir()
	cfg := Config{Enabled: true, Box: "box", WorkRoot: root}
	cfg.fill()
	s, err := NewService(home, cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.Reporter = &Reporter{}
	s.freeFn = func(string) (int, error) { return 500, nil }
	s.totalFn = func(string) (int, error) { return 1000, nil }
	s.syncFn = func(ctx context.Context, j *Job, log io.Writer) error {
		dir := filepath.Join(root, j.Game, "ci")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if recipe == "" {
			return nil
		}
		return os.WriteFile(filepath.Join(dir, string(j.Kind)+".sh"), []byte(recipe), 0o755)
	}
	return s
}

func runOne(t *testing.T, s *Service, r Request) *Job {
	t.Helper()
	j, err := s.Dispatch(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	next, ok := s.Queue.Next("")
	if !ok || next.ID != j.ID {
		t.Fatal("expected the dispatched job to start")
	}
	s.run(context.Background(), next)
	done, _ := s.Queue.Get(j.ID)
	return done
}

func TestRunSucceedsAndPassesTheRecipeContract(t *testing.T) {
	s := newTestService(t, `#!/bin/bash
set -eu
echo "game=$UE5_CI_GAME kind=$UE5_CI_KIND platform=$UE5_CI_PLATFORM sha=$UE5_CI_SHA"
test "$(pwd -P)" = "$(cd "$GAME_ROOT" && pwd -P)"
echo packaged > "$ARTIFACT_DIR/Game.zip"
`)
	j := runOne(t, s, req("MyGame", KindPackage, 'a'))
	if j.State != StateSucceeded || j.ExitCode == nil || *j.ExitCode != 0 {
		log, _ := os.ReadFile(j.LogPath)
		t.Fatalf("state %s exit %v msg %q\n%s", j.State, j.ExitCode, j.Message, log)
	}
	log, _ := os.ReadFile(j.LogPath)
	if !strings.Contains(string(log), "game=MyGame kind=package platform=Win64 sha="+sha('a')) {
		t.Fatalf("recipe env missing from log:\n%s", log)
	}
	var meta Job
	b, err := os.ReadFile(filepath.Join(j.ArtifactDir, "build.json"))
	if err != nil || json.Unmarshal(b, &meta) != nil || meta.ID != j.ID || meta.State != StateSucceeded {
		t.Fatalf("build.json beside the package: %v %s", err, b)
	}
}

func TestRunFailureExtractsErrorLines(t *testing.T) {
	s := newTestService(t, `#!/bin/bash
echo "Building 412 actions"
echo "LogInit: Display: error handling enabled"
echo "C:\\s\\Foo.cpp(172,46): error C4458: declaration of 'Owner' hides class member"
echo "Result: Failed (OtherCompilationError)"
exit 6
`)
	j := runOne(t, s, req("OtherGame", KindCompile, 'b'))
	if j.State != StateFailed || j.ExitCode == nil || *j.ExitCode != 6 {
		t.Fatalf("state %s exit %v", j.State, j.ExitCode)
	}
	if len(j.Errors) != 2 || !strings.Contains(j.Errors[0], "C4458") || !strings.Contains(j.Errors[1], "Result: Failed") {
		t.Fatalf("errors %q", j.Errors)
	}
	if _, err := os.Stat(j.ArtifactDir); !os.IsNotExist(err) {
		t.Fatal("an empty artifact dir must not be left behind")
	}
}

func TestMissingRecipeFailsByName(t *testing.T) {
	s := newTestService(t, "")
	j := runOne(t, s, req("FourthGame", KindSteam, 'c'))
	if j.State != StateFailed || !strings.Contains(j.Message, "no recipe ci/steam.sh") {
		t.Fatalf("state %s msg %q", j.State, j.Message)
	}
}

func TestCancelStopsARunningRecipe(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\nsleep 30 &\nwait\n")
	j, _ := s.Dispatch(context.Background(), req("MyGame", KindCompile, 'a'))
	next, _ := s.Queue.Next("")
	done := make(chan struct{})
	go func() { s.run(context.Background(), next); close(done) }()
	for i := 0; s.Running() == nil; i++ {
		if i > 500 {
			t.Fatal("the job never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := s.Cancel(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not stop the recipe and its children")
	}
	got, _ := s.Queue.Get(j.ID)
	if got.State != StateCanceled {
		t.Fatalf("state %s", got.State)
	}
}

func TestDiskHold(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\n")
	s.totalFn = func(string) (int, error) { return 500, nil }
	j := &Job{Request: Request{Game: "MyGame", Kind: KindCompile}}
	s.freeFn = func(string) (int, error) { return 10, nil }
	if why, never := s.diskHold(j); !strings.Contains(why, "10 GB free") || never != "" {
		t.Fatalf("hold %q never %q", why, never)
	}
	s.freeFn = func(string) (int, error) { return 60, nil }
	if why, _ := s.diskHold(j); why != "" {
		t.Fatalf("no hold expected, got %q", why)
	}
}

func TestDiskHoldUsesTheJobsNeed(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\n")
	s.totalFn = func(string) (int, error) { return 500, nil }
	s.freeFn = func(string) (int, error) { return 100, nil }
	j := &Job{Request: Request{Game: "MyGame", Kind: KindRelease, NeedGB: 150}}
	why, never := s.diskHold(j)
	if never != "" || !strings.Contains(why, "needs 150 GB") {
		t.Fatalf("hold %q never %q", why, never)
	}
	// A configured need applies when the request sends none, and the larger wins.
	j.NeedGB = 0
	s.Config.NeedGB = map[string]int{"MyGame/release": 90}
	if why, _ := s.diskHold(j); why != "" {
		t.Fatalf("90 GB need with 100 free should run, got %q", why)
	}
	s.Config.NeedGB = map[string]int{"MyGame": 120}
	if why, _ := s.diskHold(j); !strings.Contains(why, "needs 120 GB") {
		t.Fatalf("hold %q", why)
	}
}

func TestDiskHoldRefusesAJobTheVolumeCannotHold(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\n")
	s.totalFn = func(string) (int, error) { return 200, nil }
	s.freeFn = func(string) (int, error) { return 150, nil }
	j := &Job{Request: Request{Game: "MyGame", Kind: KindRelease, NeedGB: 250}}
	if why, never := s.diskHold(j); why != "" || !strings.Contains(never, "only 200 GB") {
		t.Fatalf("hold %q never %q", why, never)
	}
}

func TestPruneArtifactsKeepsNewest(t *testing.T) {
	s := newTestService(t, "")
	s.Config.KeepArtifacts = 2
	for _, id := range []string{"20261001-000000-a", "20261002-000000-b", "20261003-000000-c"} {
		_ = os.MkdirAll(filepath.Join(s.Config.ArtifactRoot, "MyGame", id), 0o755)
	}
	s.pruneArtifacts("MyGame")
	entries, _ := os.ReadDir(filepath.Join(s.Config.ArtifactRoot, "MyGame"))
	if len(entries) != 2 || entries[0].Name() != "20261002-000000-b" {
		t.Fatalf("kept %v", entries)
	}
}

func TestHTTPDispatchNeedsTokenAndReadsAreOpen(t *testing.T) {
	s := newTestService(t, "")
	h := &Handler{Service: s, Token: "tok"}
	mux := http.NewServeMux()
	h.Register(mux, func(f http.HandlerFunc) http.HandlerFunc { return f })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	body, _ := json.Marshal(req("MyGame", KindCompile, 'a'))
	resp, _ := http.Post(srv.URL+"/api/ci/jobs", "application/json", bytes.NewReader(body))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	r, _ := http.NewRequest("POST", srv.URL+"/api/ci/jobs", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer tok")
	resp, _ = http.DefaultClient.Do(r)
	var v JobView
	_ = json.NewDecoder(resp.Body).Decode(&v)
	if resp.StatusCode != http.StatusAccepted || v.State != StateQueued || v.Position != 1 {
		t.Fatalf("dispatch: %d %+v", resp.StatusCode, v)
	}
	resp, _ = http.Get(srv.URL + "/api/ci/jobs/" + v.ID)
	if resp.StatusCode != 200 {
		t.Fatalf("read: %d", resp.StatusCode)
	}
	resp, _ = http.Get(srv.URL + "/api/ci/status")
	var st StatusView
	_ = json.NewDecoder(resp.Body).Decode(&st)
	if st.Box != "box" || st.Queued != 1 {
		t.Fatalf("status %+v", st)
	}
}

func TestDispatchRefusedWhenDisabled(t *testing.T) {
	s := newTestService(t, "")
	s.Config.Enabled = false
	h := &Handler{Service: s, Token: "tok"}
	mux := http.NewServeMux()
	h.Register(mux, func(f http.HandlerFunc) http.HandlerFunc { return f })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	body, _ := json.Marshal(req("MyGame", KindCompile, 'a'))
	r, _ := http.NewRequest("POST", srv.URL+"/api/ci/jobs", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer tok")
	resp, _ := http.DefaultClient.Do(r)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("disabled box accepted a job: %d", resp.StatusCode)
	}
}

func TestWorkspaceLockHoldsTheQueue(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\necho built\n")
	// Another tool (a CI agent job) holds the workspace with a live process.
	dir := filepath.Join(s.Config.WorkRoot, LockDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "owner"), []byte(fmt.Sprintf("pid=%d\nwho=azure build 1700\n", os.Getpid())), 0o644)
	if why := s.workspaceHold(); !strings.Contains(why, "azure build 1700") {
		t.Fatalf("hold %q", why)
	}
	if _, err := AcquireLock(s.Config.WorkRoot, "me"); err == nil {
		t.Fatal("a live holder must keep the lock")
	}
	// Its process is gone: the lock is stale and the job runs, then releases.
	_ = os.WriteFile(filepath.Join(dir, "owner"), []byte("pid=999999\nwho=dead job\n"), 0o644)
	if why := s.workspaceHold(); why != "" {
		t.Fatalf("a stale lock must not hold: %q", why)
	}
	j := runOne(t, s, req("MyGame", KindCompile, 'a'))
	if j.State != StateSucceeded {
		t.Fatalf("state %s %q", j.State, j.Message)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("the job must release the lock when done")
	}
}

func TestAReplacedPATIsUsedWithoutARestart(t *testing.T) {
	t.Setenv("UE5_CI_AZURE_PAT", "old-token")
	s := newTestService(t, "#!/bin/bash\necho built\n")
	j := runOne(t, s, req("MyGame", KindCompile, 'a'))
	if j.State != StateSucceeded || s.Workspace.PAT != "old-token" || s.Reporter.token() != "old-token" {
		t.Fatalf("first build: state %s workspace %q reporter %q", j.State, s.Workspace.PAT, s.Reporter.token())
	}
	t.Setenv("UE5_CI_AZURE_PAT", "new-token")
	runOne(t, s, req("MyGame", KindCompile, 'b'))
	if s.Workspace.PAT != "new-token" || s.Reporter.token() != "new-token" {
		t.Fatalf("after the swap: workspace %q reporter %q", s.Workspace.PAT, s.Reporter.token())
	}
}

func TestRunFailsAJobTooBigForTheDiskWithoutRunningIt(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\necho ran > \"$ARTIFACT_DIR/ran\"\n")
	s.totalFn = func(string) (int, error) { return 100, nil }
	r := req("MyGame", KindRelease, 'a')
	r.NeedGB = 400
	j, err := s.Dispatch(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	var got *Job
	for time.Now().Before(deadline) {
		if got, _ = s.Queue.Get(j.ID); got.State.Terminal() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if got.State != StateFailed || !strings.Contains(got.Message, "only 100 GB") {
		t.Fatalf("state %s msg %q", got.State, got.Message)
	}
	if got.StartedAt != nil || got.LogPath != "" {
		t.Fatalf("the recipe must not run: started %v log %q", got.StartedAt, got.LogPath)
	}
}

func TestReleaseIsAValidKind(t *testing.T) {
	r := req("MyGame", KindRelease, 'a')
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	r.NeedGB = -1
	if err := r.Validate(); err == nil {
		t.Fatal("negative need_gb must be refused")
	}
}

func TestDiskHoldMeasuresTheGamesOwnVolume(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\n")
	other := t.TempDir()
	if err := os.Symlink(other, filepath.Join(s.Config.WorkRoot, "MyGame")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	var asked string
	s.freeFn = func(p string) (int, error) { asked = p; return 500, nil }
	j := &Job{Request: Request{Game: "MyGame", Kind: KindRelease}}
	if why, _ := s.diskHold(j); why != "" {
		t.Fatalf("hold %q", why)
	}
	want, _ := filepath.EvalSymlinks(other)
	if asked != want {
		t.Fatalf("measured %q, want the game's real path %q", asked, want)
	}
	// A game with no checkout yet falls back to the work root.
	j.Game = "NewGame"
	_, _ = s.diskHold(j)
	if asked != s.Config.WorkRoot {
		t.Fatalf("measured %q, want the work root %q", asked, s.Config.WorkRoot)
	}
}

func TestRunnerSkipsAJobThatDoesNotFitTheDisk(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\necho built\n")
	s.freeFn = func(string) (int, error) { return 100, nil }
	ctx := context.Background()
	big := req("BigGame", KindRelease, 'a')
	big.NeedGB = 150
	bigJob, err := s.Dispatch(ctx, big)
	if err != nil {
		t.Fatal(err)
	}
	small := req("SmallGame", KindRelease, 'b')
	small.NeedGB = 60
	smallJob, _ := s.Dispatch(ctx, small)

	if !s.runNext(ctx) {
		t.Fatal("the job that fits should have run")
	}
	if got, _ := s.Queue.Get(smallJob.ID); got.State != StateSucceeded {
		t.Fatalf("small release %s %q, want it run ahead of the big one", got.State, got.Message)
	}
	got, _ := s.Queue.Get(bigJob.ID)
	if got.State != StateQueued || !strings.Contains(got.Message, "needs 150 GB") {
		t.Fatalf("big release %s %q, want queued with its disk reason", got.State, got.Message)
	}
	if s.runNext(ctx) {
		t.Fatal("nothing fits: the runner should idle")
	}
	s.freeFn = func(string) (int, error) { return 200, nil }
	if !s.runNext(ctx) {
		t.Fatal("the big release should run once there is room")
	}
	if got, _ := s.Queue.Get(bigJob.ID); got.State != StateSucceeded {
		t.Fatalf("big release %s %q", got.State, got.Message)
	}
}

func TestRunnerTakesTheLockBeforeClaiming(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\necho built\n")
	ctx := context.Background()
	j, _ := s.Dispatch(ctx, req("MyGame", KindCompile, 'a'))
	release, err := AcquireLock(s.Config.WorkRoot, "someone else")
	if err != nil {
		t.Fatal(err)
	}
	if s.runNext(ctx) {
		t.Fatal("a held workspace must not start a job")
	}
	got, _ := s.Queue.Get(j.ID)
	if got.State != StateQueued || got.StartedAt != nil || !strings.Contains(got.Message, "someone else") {
		t.Fatalf("got %s started=%v %q", got.State, got.StartedAt, got.Message)
	}
	release()
	if !s.runNext(ctx) {
		t.Fatal("the job should run once the lock is free")
	}
	if got, _ := s.Queue.Get(j.ID); got.State != StateSucceeded {
		t.Fatalf("got %s %q", got.State, got.Message)
	}
}

func TestDrainingStartsNoJobAndKeepsTheQueue(t *testing.T) {
	s := newTestService(t, "#!/bin/bash\necho built\n")
	ctx := context.Background()
	j, _ := s.Dispatch(ctx, req("MyGame", KindCompile, 'a'))
	s.SetDraining(true)
	if s.runNext(ctx) {
		t.Fatal("a draining service must not start a job")
	}
	got, _ := s.Queue.Get(j.ID)
	if got.State != StateQueued || got.Message != DrainHold {
		t.Fatalf("got %s %q", got.State, got.Message)
	}
	s.SetDraining(false)
	if !s.runNext(ctx) {
		t.Fatal("the job should run once draining stops")
	}
}
