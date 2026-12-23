//go:build !windows

package bash_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	agent "github.com/cago-frame/agents/agent"
	"github.com/cago-frame/agents/tool"
	"github.com/cago-frame/agents/tool/bash"
)

type callResult struct {
	res *agent.ToolResultBlock
	err error
}

func callAsync(ctx context.Context, tl tool.Tool, in map[string]any) <-chan callResult {
	ch := make(chan callResult, 1)
	go func() {
		res, err := tl.Call(ctx, in)
		ch <- callResult{res, err}
	}()
	return ch
}

func waitResult(t *testing.T, ch <-chan callResult) callResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("tool call did not return")
		return callResult{}
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fileExists(p string) func() bool {
	return func() bool { _, err := os.Stat(p); return err == nil }
}

func readPID(t *testing.T, p string) int {
	t.Helper()
	var pid int
	eventually(t, "pid in "+p, func() bool {
		b, err := os.ReadFile(p) //nolint:gosec // test temp dir
		if err != nil || !strings.HasSuffix(string(b), "\n") {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	return pid
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func moveWhenReady(t *testing.T, jm *bash.JobManager, ready ...string) []string {
	t.Helper()
	for _, p := range ready {
		eventually(t, p, fileExists(p))
	}
	var moved []string
	eventually(t, "a movable command", func() bool {
		moved = append(moved, jm.BackgroundRunning()...)
		return len(moved) >= len(ready)
	})
	return moved
}

func movedText(t *testing.T, r callResult, id string) {
	t.Helper()
	if r.err != nil || r.res == nil || r.res.IsError {
		t.Fatalf("moved call: res=%+v err=%v", r.res, r.err)
	}
	text := r.res.Content[0].(agent.TextBlock).Text
	if extractShellID(t, text) != id || !strings.Contains(text, "bash_output") {
		t.Fatalf("result does not name shell %s: %q", id, text)
	}
}

func jobOf(t *testing.T, jm *bash.JobManager, id string) *bash.Job {
	t.Helper()
	j, ok := jm.Get(id)
	if !ok {
		t.Fatalf("job %s not registered", id)
	}
	return j
}

func waitJob(t *testing.T, j *bash.Job) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := j.Wait(ctx); err != nil {
		t.Fatalf("job did not finish: %v", err)
	}
}

func TestBackgroundRunning_MovesCommandAndKeepsAllOutput(t *testing.T) {
	for name, maxBytes := range map[string]int{"in memory": 0, "spilled to temp file": 64} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			jm := bash.NewJobManager()
			tl := bash.New(bash.Cwd(dir), bash.Jobs(jm), bash.MaxBytes(maxBytes))
			ch := callAsync(context.Background(), tl, map[string]any{"command": "echo $$ > pid1; seq 1 200; touch ready; " +
				"while [ ! -f go ]; do sleep 0.01; done; echo $$ > pid2; seq 201 210"})
			eventually(t, "ready", fileExists(filepath.Join(dir, "ready")))
			// let the pumps take in the early output, so it has to be carried over
			time.Sleep(100 * time.Millisecond)
			moved := moveWhenReady(t, jm, filepath.Join(dir, "ready"))

			movedText(t, waitResult(t, ch), moved[0])
			job := jobOf(t, jm, moved[0])
			pid := readPID(t, filepath.Join(dir, "pid1"))
			if !alive(pid) || job.Snapshot().Status != bash.StatusRunning {
				t.Fatalf("process should keep running, status=%s", job.Snapshot().Status)
			}
			if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			waitJob(t, job)
			if after := readPID(t, filepath.Join(dir, "pid2")); after != pid {
				t.Fatalf("pid changed: %d -> %d", pid, after)
			}

			var want strings.Builder
			for i := 1; i <= 210; i++ {
				fmt.Fprintf(&want, "%d\n", i)
			}
			res, err := bash.NewOutput(jm).Call(context.Background(), map[string]any{"shell_id": moved[0]})
			if err != nil {
				t.Fatal(err)
			}
			got := res.Content[0].(agent.TextBlock).Text
			_, body, _ := strings.Cut(got, "\n")
			if body != want.String() {
				t.Fatalf("output lost or duplicated: %q", got)
			}
		})
	}
}

func TestBackgroundRunning_MovesAllParallelCommands(t *testing.T) {
	dir := t.TempDir()
	jm := bash.NewJobManager()
	t.Cleanup(func() { _ = jm.StopAll() })
	tl := bash.New(bash.Cwd(dir), bash.Jobs(jm))
	a := callAsync(context.Background(), tl, map[string]any{"command": "touch a; sleep 30"})
	b := callAsync(context.Background(), tl, map[string]any{"command": "touch b; sleep 30"})

	moved := moveWhenReady(t, jm, filepath.Join(dir, "a"), filepath.Join(dir, "b"))
	if len(moved) != 2 || moved[0] == moved[1] {
		t.Fatalf("moved=%v", moved)
	}
	got := map[string]bool{}
	for _, ch := range []<-chan callResult{a, b} {
		r := waitResult(t, ch)
		if r.err != nil {
			t.Fatal(r.err)
		}
		got[extractShellID(t, r.res.Content[0].(agent.TextBlock).Text)] = true
	}
	if !got[moved[0]] || !got[moved[1]] {
		t.Fatalf("results %v do not match moved %v", got, moved)
	}
	if again := jm.BackgroundRunning(); len(again) != 0 {
		t.Fatalf("moved twice: %v", again)
	}
}

func TestBackgroundRunning_NothingToMove(t *testing.T) {
	jm := bash.NewJobManager()
	tl := bash.New(bash.Jobs(jm))
	if moved := jm.BackgroundRunning(); len(moved) != 0 {
		t.Fatalf("idle manager moved %v", moved)
	}
	if _, err := tl.Call(context.Background(), map[string]any{"command": "true"}); err != nil {
		t.Fatal(err)
	}
	if moved := jm.BackgroundRunning(); len(moved) != 0 {
		t.Fatalf("finished command moved: %v", moved)
	}
	if n := len(jm.List()); n != 0 {
		t.Fatalf("foreground commands must not show up as jobs: %d", n)
	}
}

func TestBackgroundRunning_RacingCompletionYieldsOneResult(t *testing.T) {
	jm := bash.NewJobManager()
	t.Cleanup(func() { _ = jm.StopAll() })
	tl := bash.New(bash.Jobs(jm))
	for i := range 100 {
		ch := callAsync(context.Background(), tl, map[string]any{"command": "echo done"})
		var moved []string
		var r callResult
		for finished := false; !finished; {
			select {
			case r = <-ch:
				finished = true
			default:
				moved = append(moved, jm.BackgroundRunning()...)
				time.Sleep(time.Duration(i%5) * 100 * time.Microsecond)
			}
		}
		moved = append(moved, jm.BackgroundRunning()...)
		if r.err != nil {
			t.Fatal(r.err)
		}
		text := r.res.Content[0].(agent.TextBlock).Text
		switch len(moved) {
		case 0:
			if text != "done\n" {
				t.Fatalf("not moved but result is %q", text)
			}
		case 1:
			movedText(t, r, moved[0])
			j := jobOf(t, jm, moved[0])
			waitJob(t, j)
			if out := j.FullOutput(); out != "done\n" {
				t.Fatalf("moved job output %q", out)
			}
		default:
			t.Fatalf("one command moved %d times", len(moved))
		}
	}
}

func TestBackgroundRunning_SurvivesTimeoutAndTurnCancel(t *testing.T) {
	dir := t.TempDir()
	jm := bash.NewJobManager()
	t.Cleanup(func() { _ = jm.StopAll() })
	tl := bash.New(bash.Cwd(dir), bash.Jobs(jm), bash.DefaultTimeout(3*time.Second))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := callAsync(ctx, tl, map[string]any{"command": "echo $$ > pid; sleep 30"})
	pid := readPID(t, filepath.Join(dir, "pid"))
	moved := moveWhenReady(t, jm, filepath.Join(dir, "pid"))
	movedText(t, waitResult(t, ch), moved[0])

	cancel()
	time.Sleep(3500 * time.Millisecond)
	if !alive(pid) || jobOf(t, jm, moved[0]).Snapshot().Status != bash.StatusRunning {
		t.Fatal("moved command was killed by the foreground timeout or the turn cancel")
	}
}

func TestBackgroundRunning_CanceledTurnIsNotMoved(t *testing.T) {
	dir := t.TempDir()
	jm := bash.NewJobManager()
	t.Cleanup(func() { _ = jm.StopAll() })
	tl := bash.New(bash.Cwd(dir), bash.Jobs(jm))
	ctx, cancel := context.WithCancel(context.Background())
	ch := callAsync(ctx, tl, map[string]any{"command": "touch ready; sleep 30"})
	eventually(t, "ready", fileExists(filepath.Join(dir, "ready")))
	cancel()
	if moved := jm.BackgroundRunning(); len(moved) != 0 {
		t.Fatalf("moved a canceled command: %v", moved)
	}
	if r := waitResult(t, ch); r.err == nil || !strings.Contains(r.err.Error(), "Command aborted") {
		t.Fatalf("res=%+v err=%v", r.res, r.err)
	}
}

func TestBackgroundRunning_StopAllKillsProcessTree(t *testing.T) {
	dir := t.TempDir()
	jm := bash.NewJobManager()
	tl := bash.New(bash.Cwd(dir), bash.Jobs(jm))
	ch := callAsync(context.Background(), tl, map[string]any{"command": "sleep 30 & echo $! > child; echo $$ > pid; wait"})
	child := readPID(t, filepath.Join(dir, "child"))
	pid := readPID(t, filepath.Join(dir, "pid"))
	moved := moveWhenReady(t, jm, filepath.Join(dir, "pid"))
	movedText(t, waitResult(t, ch), moved[0])

	if err := jm.StopAll(); err != nil {
		t.Fatal(err)
	}
	waitJob(t, jobOf(t, jm, moved[0]))
	eventually(t, "process tree to die", func() bool { return !alive(pid) && !alive(child) })
}

// The shell of "server &" exits at once while the child keeps the call waiting.
func TestBackgroundRunning_StopAllKillsChildOfExitedShell(t *testing.T) {
	dir := t.TempDir()
	jm := bash.NewJobManager()
	tl := bash.New(bash.Cwd(dir), bash.Jobs(jm))
	ch := callAsync(context.Background(), tl, map[string]any{"command": "sleep 30 & echo $! > child"})
	child := readPID(t, filepath.Join(dir, "child"))
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	time.Sleep(200 * time.Millisecond) // let the shell exit
	moved := moveWhenReady(t, jm, filepath.Join(dir, "child"))
	movedText(t, waitResult(t, ch), moved[0])

	if err := jm.StopAll(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "child to die", func() bool { return !alive(child) })
}

func TestBackgroundRunning_UnavailableWithoutJobs(t *testing.T) {
	dir := t.TempDir()
	jm := bash.NewJobManager()
	tl := bash.New(bash.Cwd(dir))
	ch := callAsync(context.Background(), tl, map[string]any{"command": "touch ready; while [ ! -f go ]; do sleep 0.01; done; echo fin"})
	eventually(t, "ready", fileExists(filepath.Join(dir, "ready")))
	if moved := jm.BackgroundRunning(); len(moved) != 0 {
		t.Fatalf("moved %v", moved)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := waitResult(t, ch); r.err != nil || r.res.Content[0].(agent.TextBlock).Text != "fin\n" {
		t.Fatalf("res=%+v err=%v", r.res, r.err)
	}
}
