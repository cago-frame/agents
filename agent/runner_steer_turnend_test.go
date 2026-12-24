package agent_test

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	agent "github.com/cago-frame/agents/agent"
	"github.com/cago-frame/agents/provider"
	"github.com/cago-frame/agents/provider/providertest"
)

// endlessStop answers every request with a plain final reply, so a turn only
// ends once nothing is steered into it (or MaxSteps is hit).
func endlessStop(n int) *providertest.Mock {
	prov := providertest.New()
	for range n {
		prov.QueueStream(
			provider.StreamChunk{ContentDelta: "ok"},
			provider.StreamChunk{FinishReason: provider.FinishStop},
		)
	}
	return prov
}

// steerIDs runs the events of one turn and returns the consumed steer ids.
func steerIDs(events func(func(agent.Event) bool)) []string {
	var ids []string
	for ev := range events {
		if ev.Kind == agent.EventSteerConsumed {
			ids = append(ids, ev.SteerID)
		}
	}
	return ids
}

// nudges counts the steered user messages in a model request or conversation.
func nudges(msgs []agent.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == agent.RoleUser && textOfBlocks(m.Content) != "hi" {
			n++
		}
	}
	return n
}

// Every Steer racing the end of a turn is delivered to a model request of that
// turn, handed back as undelivered, or rejected with ErrSteerNoActiveTurn.
func TestSteer_RacingTurnEndIsNeverLost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		maxSteps int
		cancel   bool
	}{
		{name: "natural end", maxSteps: 50},
		{name: "max steps", maxSteps: 3},
		{name: "cancel", maxSteps: 50, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 200 {
				prov := endlessStop(tc.maxSteps)
				conv := agent.NewConversation()
				r := agent.New(prov, agent.MaxSteps(tc.maxSteps)).Runner(conv)
				events, err := r.Send(context.Background(), "hi")
				if err != nil {
					t.Fatalf("send: %v", err)
				}

				accepted := 0
				var wg sync.WaitGroup
				wg.Add(1)
				go func() {
					defer wg.Done()
					// Bounded so the natural-end case can reach its end.
					for accepted < 20 {
						err := r.Steer(context.Background(), "nudge")
						if errors.Is(err, agent.ErrSteerNoActiveTurn) {
							return
						}
						if err != nil {
							t.Errorf("steer: %v", err)
							return
						}
						accepted++
						if tc.cancel && accepted == 10 {
							_ = r.Cancel("stop")
						}
					}
				}()
				consumed := len(steerIDs(events))
				wg.Wait()
				undelivered := len(r.TakeUndeliveredSteers())
				_ = r.Close()

				if consumed+undelivered != accepted {
					t.Fatalf("accepted %d, consumed %d, undelivered %d", accepted, consumed, undelivered)
				}
				if got := nudges(conv.Messages()); got != consumed {
					t.Fatalf("conversation has %d steers, %d reported consumed", got, consumed)
				}
			}
		})
	}
}

// A provider that closes its stream without a finish reason still ends the turn.
func TestSteer_DuringStreamWithoutFinishReasonIsAnswered(t *testing.T) {
	prov := providertest.New().
		QueueStream(provider.StreamChunk{ContentDelta: "cut"}).
		QueueStream(
			provider.StreamChunk{ContentDelta: "answered"},
			provider.StreamChunk{FinishReason: provider.FinishStop},
		)
	r := agent.New(prov).Runner(agent.NewConversation())
	defer func() { _ = r.Close() }()

	events, err := r.Send(context.Background(), "hi")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	var consumed []string
	for ev := range events {
		if ev.Kind == agent.EventTextDelta && ev.Delta == "cut" {
			if err := r.Steer(context.Background(), "more", agent.WithSteerID("q1")); err != nil {
				t.Errorf("steer: %v", err)
			}
		}
		if ev.Kind == agent.EventSteerConsumed {
			consumed = append(consumed, ev.SteerID)
		}
	}
	if len(consumed) != 1 || consumed[0] != "q1" {
		t.Fatalf("consumed = %v, want [q1]", consumed)
	}
	if got := len(prov.Received()); got != 2 {
		t.Fatalf("model requests = %d, want 2", got)
	}
}

// Aims one Steer at the gap between the last queue check and the turn closing:
// MessageEnd is emitted just before it, and the spin count sweeps across it.
func TestSteer_AtFinalReplyIsNeverLost(t *testing.T) {
	for i := range 3000 {
		var replied atomic.Bool
		r := agent.New(endlessStop(2)).Runner(agent.NewConversation())
		unsubscribe := r.OnEvent(agent.OnlyKinds(agent.EventMessageEnd), func(context.Context, agent.Event) {
			replied.Store(true)
		})
		events, err := r.Send(context.Background(), "hi")
		if err != nil {
			t.Fatalf("send: %v", err)
		}

		var accepted atomic.Int32
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !replied.Load() {
				runtime.Gosched()
			}
			var spin atomic.Int32
			for range i % 500 {
				spin.Add(1)
			}
			err := r.Steer(context.Background(), "late")
			switch {
			case err == nil:
				accepted.Add(1)
			case !errors.Is(err, agent.ErrSteerNoActiveTurn):
				t.Errorf("steer: %v", err)
			}
		}()
		consumed := len(steerIDs(events))
		replied.Store(true)
		wg.Wait()
		consumed += len(r.TakeUndeliveredSteers())
		unsubscribe()
		_ = r.Close()

		if got := int(accepted.Load()); consumed != got {
			t.Fatalf("iteration %d: accepted %d steers, delivered or handed back %d", i, got, consumed)
		}
	}
}
