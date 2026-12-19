package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	harness "vantaloom.dev/proto/gen/vantaloom/harness/v1"
	acp "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1/acp_hostv1connect"
	conv "vantaloom.dev/proto/gen/vantaloom/plugins/conversations/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/conversations/v1/conversationsv1connect"
	"vantaloom.dev/sdk/go/plugin"
)

type compactFixture struct {
	acp_hostv1connect.AcpHostServiceClient
	conversationsv1connect.ConversationsServiceClient
	calls chan string
}

func (f *compactFixture) CompactSession(_ context.Context, r *connect.Request[acp.CompactSessionRequest]) (*connect.Response[acp.CompactSessionResponse], error) {
	f.calls <- r.Msg.GetConversationId()
	return connect.NewResponse(&acp.CompactSessionResponse{Compacted: true, PostTokens: 200}), nil
}

func (f *compactFixture) GetConversation(context.Context, *connect.Request[conv.GetConversationRequest]) (*connect.Response[conv.GetConversationResponse], error) {
	return connect.NewResponse(&conv.GetConversationResponse{Conversation: &conv.ConversationItem{ContextUsedTokens: 805, ContextWindowTokens: 1000}}), nil
}

func (f *compactFixture) ListRounds(context.Context, *connect.Request[conv.ListRoundsRequest]) (*connect.Response[conv.ListRoundsResponse], error) {
	return connect.NewResponse(&conv.ListRoundsResponse{}), nil
}

func TestCompactToolAndHardLimitShareCooldown(t *testing.T) {
	g := testGuardian(t)
	host := plugin.NewHost(t.Context())
	defer host.Close()
	f := &compactFixture{calls: make(chan string, 4)}
	g.inflight = map[string]bool{}
	g.hostCli = f
	g.conversationsCli = f
	if err := host.Register(plugin.Descriptor{ID: "official.context-guardian", DefaultEnabled: true, Apply: func(s *plugin.Scope) error { g.scope = s; return nil }}); err != nil {
		t.Fatal(err)
	}
	if g.scope == nil {
		t.Fatal("plugin not active")
	}
	ctx := t.Context()
	invoke := func(id, base string) (string, error) {
		res, err := g.InvokeCapabilityTool(ctx, connect.NewRequest(&harness.InvokeCapabilityToolRequest{ToolName: compactTool, ConversationId: id, AgentKind: base}))
		if err != nil {
			return "", err
		}
		return res.Msg.GetContentText(), nil
	}
	if _, err := invoke("other", "codex"); err == nil {
		t.Fatal("accepted an unrelated runtime")
	}
	if msg, err := invoke("manual", "pi"); err != nil || !strings.Contains(msg, "已安排") {
		t.Fatal(msg, err)
	}
	g.evaluateFact(fact("auto", 900, 1000, 0), true)
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case id := <-f.calls:
			seen[id] = true
		case <-time.After(3 * time.Second):
			t.Fatal("missing compaction", seen)
		}
	}
	if !seen["manual"] || !seen["auto"] {
		t.Fatal(seen)
	}
	if msg, err := invoke("manual", "pi"); err != nil || !strings.Contains(msg, "重复") {
		t.Fatal(msg, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		g.inflightMu.Lock()
		idle := len(g.inflight) == 0
		g.inflightMu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("compaction did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.calls) != 0 {
		t.Fatal("duplicate request")
	}
	if msg, err := g.historyNotice(ctx, "auto"); err != nil || !strings.Contains(msg, "vantaloom_session_events") {
		t.Fatal(msg, err)
	}
	if msg, err := g.historyNotice(ctx, "auto"); err != nil || msg != "" {
		t.Fatal(msg, err)
	}
}
