package agent_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	agent "github.com/cago-frame/agents/agent"
	"github.com/cago-frame/agents/provider"
	"github.com/cago-frame/agents/provider/providertest"
)

// Given a turn busy in a tool call, when image and text steers are queued and
// one is removed, then the next model request carries the rest in order and the
// consumed events carry their blocks and ids.
func TestSteerBlocks_ImageReachesNextRequestInOrder(t *testing.T) {
	args, _ := json.Marshal(map[string]any{"text": "go"})
	prov := providertest.New().
		QueueStream(
			provider.StreamChunk{ToolCallDelta: &provider.ToolCallDelta{Index: 0, ID: "t1", Name: "Echo", ArgsDelta: string(args)}},
			provider.StreamChunk{FinishReason: provider.FinishToolCalls},
		).
		QueueStream(
			provider.StreamChunk{ContentDelta: "seen"},
			provider.StreamChunk{FinishReason: provider.FinishStop},
		)
	r := agent.New(prov, agent.Tools(echoTool{})).Runner(agent.NewConversation())
	defer func() { _ = r.Close() }()

	img := agent.ImageBlock{MediaType: "image/png", Source: agent.BlobSource{Inline: []byte("png")}}
	withImage := []agent.ContentBlock{agent.TextBlock{Text: "look"}, img}
	imageOnly := []agent.ContentBlock{img}

	events, err := r.Send(context.Background(), "first")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	var consumed []agent.Event
	for ev := range events {
		switch ev.Kind {
		case agent.EventPreToolUse:
			blocks := append([]agent.ContentBlock(nil), withImage...)
			if err := r.SteerBlocks(context.Background(), blocks, agent.WithSteerID("q1")); err != nil {
				t.Errorf("steer q1: %v", err)
			}
			blocks[0] = agent.TextBlock{Text: "mutated by caller"}
			if err := r.SteerBlocks(context.Background(), []agent.ContentBlock{agent.TextBlock{Text: "drop"}, img}, agent.WithSteerID("q2")); err != nil {
				t.Errorf("steer q2: %v", err)
			}
			if err := r.SteerBlocks(context.Background(), imageOnly, agent.WithSteerID("q3")); err != nil {
				t.Errorf("steer q3: %v", err)
			}
			if !r.RemovePendingSteer("q2") {
				t.Errorf("remove q2 failed")
			}
		case agent.EventSteerConsumed:
			consumed = append(consumed, ev)
		}
	}

	if len(consumed) != 2 || consumed[0].SteerID != "q1" || consumed[1].SteerID != "q3" {
		t.Fatalf("consumed = %+v, want q1 then q3", consumed)
	}
	if consumed[0].Delta != "look" || !reflect.DeepEqual(consumed[0].Blocks, withImage) {
		t.Fatalf("q1 event delta=%q blocks=%+v", consumed[0].Delta, consumed[0].Blocks)
	}
	if consumed[1].Delta != "" || !reflect.DeepEqual(consumed[1].Blocks, imageOnly) {
		t.Fatalf("q3 event delta=%q blocks=%+v", consumed[1].Delta, consumed[1].Blocks)
	}

	reqs := prov.Received()
	if len(reqs) != 2 {
		t.Fatalf("model requests = %d, want 2", len(reqs))
	}
	msgs := reqs[1].Messages
	got := msgs[len(msgs)-2:]
	image := provider.MessagePart{Type: provider.MessagePartImage, Image: &provider.MessageImage{MediaType: "image/png", Inline: []byte("png")}}
	want := [][]provider.MessagePart{
		{{Type: provider.MessagePartText, Text: "look"}, image},
		{image},
	}
	for i, m := range got {
		if m.Role != provider.RoleUser || !reflect.DeepEqual(m.MultiContent, want[i]) {
			t.Fatalf("request message %d = %+v, want parts %+v", i, m, want[i])
		}
	}
}
