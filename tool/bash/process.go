package bash

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"sync"
	"time"

	agent "github.com/cago-frame/agents/agent"
	"github.com/cago-frame/agents/tool"
)

// process 是一个已启动的 shell。它不挂在任何调用方的 ctx 上，只由 cancel 结束，
// 这样前台命令才能中途转成后台任务。
type process struct {
	cmd    *exec.Cmd
	group  *procGroup
	ctx    context.Context
	cancel context.CancelFunc
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func startProcess(cfg *config, resolvedCmd string) (*process, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, cfg.shell, append(cfg.shellArgs, resolvedCmd)...) //nolint:gosec // command is a deliberate tool input
	if cfg.cwd != "" {
		cmd.Dir = cfg.cwd
	}
	if cfg.env != nil {
		cmd.Env = cfg.env
	}
	group := newProcGroup(cmd)
	cmd.Cancel = group.kill

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("bash: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("bash: stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("bash: start: %w", err)
	}
	group.started()
	return &process{cmd: cmd, group: group, ctx: ctx, cancel: cancel, stdout: stdout, stderr: stderr}, nil
}

// wait 把输出送进 sink（stdout 与 stderr 并发调用），直到进程结束并释放资源。
func (p *process) wait(sink func([]byte)) error {
	var wg sync.WaitGroup
	wg.Add(2)
	go pump(&wg, p.stdout, sink)
	go pump(&wg, p.stderr, sink)
	awaitPumps(p.ctx, &wg, p.stdout, p.stderr)
	err := p.cmd.Wait()
	p.group.release()
	p.cancel()
	return err
}

// foreground 是一次还没返回的前台调用。job 与 waitErr 在 moved / done 关闭前写定。
type foreground struct {
	command   string
	startedAt time.Time
	turn      context.Context // 已取消 / 超时的命令不能再转后台
	proc      *process
	output    *collector

	moved chan struct{}
	done  chan struct{}

	job     *Job
	waitErr error
}

// BackgroundRunning 把所有正在跑的前台命令转成后台任务，返回它们的 shell id（按启动顺序）；
// 没有可转的命令时返回空。对应的工具调用立即带着 shell id 返回，进程不受影响，
// 此后不再受前台超时与本轮取消约束。可从任意 goroutine 调用。
func (m *JobManager) BackgroundRunning() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var moved []string
	for _, fg := range m.foreground {
		if fg.turn.Err() != nil {
			continue
		}
		job := newJob(fg.command, fg.startedAt, fg.proc)
		fg.output.handOver(job)
		fg.job = job
		m.jobs[job.ID] = job
		moved = append(moved, job.ID)
		close(fg.moved)
	}
	m.foreground = slices.DeleteFunc(m.foreground, func(fg *foreground) bool { return fg.job != nil })
	return moved
}

func (m *JobManager) track(fg *foreground) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.foreground = append(m.foreground, fg)
}

// untrack 让 fg 不再可转后台；返回 false 表示它已经转走了。m 可为 nil。
func (m *JobManager) untrack(fg *foreground) bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if fg.job != nil {
		return false
	}
	m.foreground = slices.DeleteFunc(m.foreground, func(x *foreground) bool { return x == fg })
	return true
}

// settle 记下进程结束：已转后台的归后台任务收尾，否则交还给前台调用。
func (m *JobManager) settle(fg *foreground, waitErr error) {
	if m.untrack(fg) {
		fg.waitErr = waitErr
		close(fg.done)
		return
	}
	fg.job.finish(waitErr)
}

func newJob(command string, startedAt time.Time, p *process) *Job {
	return &Job{
		ID:        newJobID(),
		Command:   command,
		StartedAt: startedAt,
		cmd:       p.cmd,
		group:     p.group,
		status:    StatusRunning,
		cancel:    p.cancel,
		doneCh:    make(chan struct{}),
	}
}

func (j *Job) write(p []byte) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.output.Write(p)
}

// finish 按 cmd.Wait 的结果定下终态。
func (j *Job) finish(waitErr error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.endedAt = time.Now()
	var ee *exec.ExitError
	switch {
	case j.killed:
		j.status = StatusKilled
	case waitErr == nil:
		j.status = StatusCompleted
		j.exitCode = 0
	case errors.As(waitErr, &ee):
		j.status = StatusCompleted
		j.exitCode = ee.ExitCode()
	default:
		j.status = StatusError
		j.exitErr = waitErr
		j.exitCode = -1
	}
	close(j.doneCh)
}

func movedResult(id string) *agent.ToolResultBlock {
	return tool.TextResult(fmt.Sprintf(
		"The command was moved to the background and is still running as bash %s. Use bash_output with shell_id=%q to retrieve stdout/stderr, including what it has printed so far; kill_shell to terminate.",
		id, id,
	))
}
