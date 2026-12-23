//go:build !windows

package coding

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cago-frame/agents/agent"
	"github.com/cago-frame/agents/provider"
	"github.com/cago-frame/agents/provider/providertest"
)

func TestSystem_BackgroundRunning_MovesParentBashAndCloseStopsIt(t *testing.T) {
	mock := providertest.New().
		QueueStream(
			provider.StreamChunk{ToolCallDelta: &provider.ToolCallDelta{Index: 0, ID: "c1", Name: "bash", ArgsDelta: `{"command":"echo $$ > pid; sleep 30"}`}},
			provider.StreamChunk{FinishReason: provider.FinishToolCalls},
		).
		QueueStream(
			provider.StreamChunk{ContentDelta: "ok"},
			provider.StreamChunk{FinishReason: provider.FinishStop},
		)
	cwd := t.TempDir()
	sys, err := New(t.Context(), mock, cwd, WithoutContextFiles(), WithoutSkills(), WithoutSlashCommands(), WithoutCompaction())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sys.Close(context.Background()) })

	r := sys.Agent().Runner(agent.NewConversation())
	t.Cleanup(func() { _ = r.Close() })
	turn := make(chan error, 1)
	go func() { turn <- r.Wait(context.Background(), "go") }()

	var pid int
	var moved []string
	deadline := time.Now().Add(10 * time.Second)
	for len(moved) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("nothing moved")
		}
		if b, err := os.ReadFile(filepath.Join(cwd, "pid")); err == nil && strings.HasSuffix(string(b), "\n") { //nolint:gosec // test temp dir
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			moved = sys.BackgroundRunning()
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-turn:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("turn did not continue after the move")
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("moved command should still be running after the turn")
	}

	if err := sys.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatal("Close did not stop the moved command")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if again := sys.BackgroundRunning(); len(again) != 0 {
		t.Fatalf("moved after Close: %v", again)
	}
}
