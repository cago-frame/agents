package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"reflect"
	"testing"

	agent "github.com/cago-frame/agents/agent"
	"github.com/cago-frame/agents/provider"
	"github.com/cago-frame/agents/provider/providertest"
)

var steerImage = agent.ImageBlock{MediaType: "image/png", Source: agent.BlobSource{Inline: []byte("png")}}

func wantSteers() []agent.UndeliveredSteer {
	return []agent.UndeliveredSteer{
		{ID: "q1", Blocks: []agent.ContentBlock{agent.TextBlock{Text: "expanded"}}, DisplayText: "@raw"},
		{ID: "q2", Blocks: []agent.ContentBlock{steerImage}},
	}
}

func steerBoth(t *testing.T, r *agent.Runner) {
	t.Helper()
	if err := r.Steer(context.Background(), "expanded", agent.WithSteerID("q1"), agent.WithSteerDisplay("@raw")); err != nil {
		t.Errorf("steer q1: %v", err)
	}
	if err := r.SteerBlocks(context.Background(), []agent.ContentBlock{steerImage}, agent.WithSteerID("q2")); err != nil {
		t.Errorf("steer q2: %v", err)
	}
}

func textChunks(ctx context.Context) <-chan provider.StreamChunk {
	ch := make(chan provider.StreamChunk, 2)
	ch <- provider.StreamChunk{ContentDelta: "working"}
	ch <- provider.StreamChunk{FinishReason: provider.FinishStop}
	close(ch)
	return ch
}

func toolChunks() []provider.StreamChunk {
	args, _ := json.Marshal(map[string]any{"text": "go"})
	return []provider.StreamChunk{
		{ToolCallDelta: &provider.ToolCallDelta{Index: 0, ID: "t1", Name: "Echo", ArgsDelta: string(args)}},
		{FinishReason: provider.FinishToolCalls},
	}
}

type steerEnding struct {
	name string
	prov func() *providertest.Mock
	opts []agent.Option
	// during is run on every event; it returns false to abandon the iterator.
	during func(t *testing.T, r *agent.Runner, ev agent.Event) bool
	// inTool runs inside the tool call of the turn.
	inTool func(t *testing.T, r *agent.Runner, c *agent.ToolContext)
}

func onEvent(kind agent.EventKind, fn func(t *testing.T, r *agent.Runner) bool) func(*testing.T, *agent.Runner, agent.Event) bool {
	return func(t *testing.T, r *agent.Runner, ev agent.Event) bool {
		if ev.Kind != kind {
			return true
		}
		return fn(t, r)
	}
}

func steerAndContinue(t *testing.T, r *agent.Runner) bool {
	steerBoth(t, r)
	return true
}

func steerEndings() []steerEnding {
	text := func() *providertest.Mock { return providertest.New().QueueStreamFunc(textChunks) }
	tool := func() *providertest.Mock { return providertest.New().QueueStream(toolChunks()...) }
	return []steerEnding{
		{
			name: "max steps after a tool", prov: tool, opts: []agent.Option{agent.MaxSteps(1)},
			inTool: func(t *testing.T, r *agent.Runner, c *agent.ToolContext) { steerBoth(t, r); c.Next() },
		},
		{
			name: "max steps on the final reply", prov: text, opts: []agent.Option{agent.MaxSteps(1)},
			during: onEvent(agent.EventTextDelta, steerAndContinue),
		},
		{
			name: "stop hook", prov: tool,
			inTool: func(t *testing.T, r *agent.Runner, c *agent.ToolContext) { steerBoth(t, r); c.Next(); c.Stop = true },
		},
		{
			name: "cancel while streaming", prov: text,
			during: onEvent(agent.EventTextDelta, func(t *testing.T, r *agent.Runner) bool {
				steerBoth(t, r)
				_ = r.Cancel("stop")
				return true
			}),
		},
		{
			name: "cancel during a tool", prov: tool,
			inTool: func(t *testing.T, r *agent.Runner, c *agent.ToolContext) {
				steerBoth(t, r)
				_ = r.Cancel("stop")
				c.Next()
			},
		},
		{
			name: "cancel after the final reply", prov: text,
			during: onEvent(agent.EventMessageEnd, func(t *testing.T, r *agent.Runner) bool {
				steerBoth(t, r)
				_ = r.Cancel("stop")
				return true
			}),
		},
		{
			name: "provider error",
			prov: func() *providertest.Mock {
				return providertest.New().QueueStream(
					provider.StreamChunk{ContentDelta: "working"},
					provider.StreamChunk{Err: errors.New("boom")},
				)
			},
			during: onEvent(agent.EventTextDelta, steerAndContinue),
		},
		{
			name: "abandoned iterator", prov: text,
			during: onEvent(agent.EventTextDelta, func(t *testing.T, r *agent.Runner) bool {
				steerBoth(t, r)
				return false
			}),
		},
	}
}

// runEnding runs one turn of tc and checks that nothing steered was delivered.
func runEnding(t *testing.T, tc steerEnding) (*agent.Runner, *providertest.Mock) {
	t.Helper()
	prov := tc.prov()
	var r *agent.Runner
	opts := append([]agent.Option{agent.Tools(echoTool{}), agent.Use("", func(c *agent.ToolContext) {
		if tc.inTool != nil {
			tc.inTool(t, r, c)
			return
		}
		c.Next()
	})}, tc.opts...)
	conv := agent.NewConversation()
	r = agent.New(prov, opts...).Runner(conv)
	t.Cleanup(func() { _ = r.Close() })

	events, err := r.Send(context.Background(), "hi")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	for ev := range events {
		if ev.Kind == agent.EventSteerConsumed {
			t.Errorf("steer %s reported consumed", ev.SteerID)
		}
		if tc.during != nil && !tc.during(t, r, ev) {
			break
		}
	}
	if got := nudges(conv.Messages()); got != 0 {
		t.Errorf("conversation holds %d undelivered steers", got)
	}
	if err := r.Steer(context.Background(), "late"); !errors.Is(err, agent.ErrSteerNoActiveTurn) {
		t.Errorf("late steer: %v, want ErrSteerNoActiveTurn", err)
	}
	return r, prov
}

func nextTurn(t *testing.T, r *agent.Runner, prov *providertest.Mock, send func() (iter.Seq[agent.Event], error)) {
	t.Helper()
	prov.QueueStreamFunc(textChunks)
	before := len(prov.Received())
	events, err := send()
	if err != nil {
		t.Fatalf("next turn: %v", err)
	}
	if got := steerIDs(events); len(got) != 0 {
		t.Errorf("next turn consumed %v", got)
	}
	reqs := prov.Received()
	if len(reqs) != before+1 {
		t.Fatalf("next turn made %d requests, want 1", len(reqs)-before)
	}
	for _, m := range reqs[before].Messages {
		if m.Content == "expanded" || len(m.MultiContent) != 0 {
			t.Errorf("next turn request carries a steer: %+v", m)
		}
	}
}

func TestSteer_UndeliveredIsHandedBack(t *testing.T) {
	for _, tc := range steerEndings() {
		t.Run(tc.name, func(t *testing.T) {
			r, prov := runEnding(t, tc)
			if got := r.TakeUndeliveredSteers(); !reflect.DeepEqual(got, wantSteers()) {
				t.Errorf("undelivered = %+v", got)
			}
			if got := r.TakeUndeliveredSteers(); len(got) != 0 {
				t.Errorf("second take = %+v, want empty", got)
			}
			nextTurn(t, r, prov, func() (iter.Seq[agent.Event], error) { return r.Send(context.Background(), "hi") })
		})
	}
}

func TestSteer_UndeliveredStaysOutOfLaterTurnUntilTaken(t *testing.T) {
	for _, tc := range steerEndings() {
		t.Run(tc.name, func(t *testing.T) {
			r, prov := runEnding(t, tc)
			nextTurn(t, r, prov, func() (iter.Seq[agent.Event], error) { return r.Send(context.Background(), "hi") })
			if got := r.TakeUndeliveredSteers(); !reflect.DeepEqual(got, wantSteers()) {
				t.Errorf("undelivered = %+v", got)
			}
		})
	}
}

func TestSteer_UndeliveredCanBeRemovedOrCleared(t *testing.T) {
	for _, tc := range steerEndings() {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := runEnding(t, tc)
			if !r.RemovePendingSteer("q1") {
				t.Errorf("remove q1 failed")
			}
			if got := r.ClearPendingSteers(); !reflect.DeepEqual(got, []string{"q2"}) {
				t.Errorf("cleared = %v, want [q2]", got)
			}
			if got := r.TakeUndeliveredSteers(); len(got) != 0 {
				t.Errorf("take after clear = %+v", got)
			}
		})
	}
}

// An iterator that is never ranged over must not leak its steers into the next.
func TestSteer_NeverIteratedTurnKeepsSteersOut(t *testing.T) {
	prov := providertest.New()
	r := agent.New(prov).Runner(agent.NewConversation())
	defer func() { _ = r.Close() }()
	if _, err := r.Send(context.Background(), "hi"); err != nil {
		t.Fatalf("send: %v", err)
	}
	steerBoth(t, r)
	nextTurn(t, r, prov, func() (iter.Seq[agent.Event], error) { return r.Send(context.Background(), "hi") })
	if got := r.TakeUndeliveredSteers(); !reflect.DeepEqual(got, wantSteers()) {
		t.Errorf("undelivered = %+v", got)
	}
}

// Abandoning on the first consumed event leaves the rest of the batch undelivered.
func TestSteer_AbandonedMidBatchHandsBackTheRest(t *testing.T) {
	prov := providertest.New().QueueStream(toolChunks()...)
	var r *agent.Runner
	conv := agent.NewConversation()
	r = agent.New(prov, agent.Tools(echoTool{}), agent.Use("", func(c *agent.ToolContext) {
		steerBoth(t, r)
		c.Next()
	})).Runner(conv)
	defer func() { _ = r.Close() }()

	events, err := r.Send(context.Background(), "hi")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	for ev := range events {
		if ev.Kind == agent.EventSteerConsumed {
			break
		}
	}
	if got := r.TakeUndeliveredSteers(); !reflect.DeepEqual(got, wantSteers()[1:]) {
		t.Errorf("undelivered = %+v, want q2", got)
	}
	if got := nudges(conv.Messages()); got != 1 {
		t.Errorf("conversation holds %d steers, want 1", got)
	}
}
