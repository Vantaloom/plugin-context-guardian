package main

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	commonv1 "vantaloom.dev/proto/gen/vantaloom/common/v1"
	harnessv1 "vantaloom.dev/proto/gen/vantaloom/harness/v1"
	conversationsv1 "vantaloom.dev/proto/gen/vantaloom/plugins/conversations/v1"
	"vantaloom.dev/sdk/go/contextguardian"
)

const compactTool = "vantaloom_compact_context"

func (g *guardian) DescribeCapabilities(context.Context, *connect.Request[harnessv1.DescribeCapabilitiesRequest]) (*connect.Response[harnessv1.DescribeCapabilitiesResponse], error) {
	const id = "official.context-guardian"
	return connect.NewResponse(&harnessv1.DescribeCapabilitiesResponse{
		PluginId: id, PluginVersion: "1.0.0",
		Tools: []*harnessv1.CapabilityToolDescriptor{{
			Name: compactTool, OwnerPluginId: id, Title: "压缩当前上下文",
			Description:     "在当前步骤结束时安排压缩当前会话。调用后请结束本轮，宿主会在会话空闲时压缩。用 vantaloom_session_events 按需回读历史。",
			InputSchemaJson: `{"type":"object","properties":{},"additionalProperties":false}`,
			RiskLevel:       harnessv1.CapabilityRiskLevel_CAPABILITY_RISK_LEVEL_WORKSPACE_WRITE,
			CrossAgent:      true, AlwaysLoad: true,
		}},
	}), nil
}

func (g *guardian) InvokeCapabilityTool(ctx context.Context, req *connect.Request[harnessv1.InvokeCapabilityToolRequest]) (*connect.Response[harnessv1.InvokeCapabilityToolResponse], error) {
	id, base := req.Msg.GetConversationId(), req.Msg.GetAgentKind()
	if req.Msg.GetToolName() != compactTool || id == "" || !targetRuntime(base, "") || g.store.settings().Disabled {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("此会话未启用上下文守护"))
	}
	fact, ok, err := g.factFromConversation(ctx, id, base, base)
	if err != nil {
		return nil, err
	}
	if !ok || fact.UsedTokens == 0 || fact.WindowTokens == 0 {
		return connect.NewResponse(&harnessv1.InvokeCapabilityToolResponse{IsError: true, ContentText: "尚无实测上下文用量"}), nil
	}
	scheduled, err := g.requestAutoCompaction(contextguardian.UsageFact{ConversationID: id, BaseRuntimeID: base})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if !scheduled {
		return connect.NewResponse(&harnessv1.InvokeCapabilityToolResponse{ContentText: "正在压缩或刚刚请求过压缩，请勿重复调用。"}), nil
	}
	return connect.NewResponse(&harnessv1.InvokeCapabilityToolResponse{ContentText: "已安排压缩，请结束当前轮次。"}), nil
}

// Read only the recent index. Older content stays accessible through the existing session tool.
func (g *guardian) historyNotice(ctx context.Context, id string) (string, error) {
	g.store.mu.Lock()
	st := g.store.disk.Conversations[id]
	disabled := g.store.disk.Settings.Disabled
	g.store.mu.Unlock()
	if disabled || !st.HistoryPending {
		return "", nil
	}
	res, err := g.conversationsCli.ListRounds(ctx, connect.NewRequest(&conversationsv1.ListRoundsRequest{
		Target: &commonv1.NodeTarget{NodeId: "local"}, ConversationId: id, Page: &commonv1.PageRequest{Limit: 6},
	}))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "压缩前的会话记录可用 vantaloom_session_events 回读，session_id=%q，action=round 时传入 round_id。最近轮次如下。", id)
	for _, round := range res.Msg.GetRounds() {
		lead := round.GetLeadEvent()
		title := strings.TrimSpace(lead.GetTitle())
		if title == "" {
			title = lead.GetDetail()
		}
		fmt.Fprintf(&b, "\n#%d round_id=%q %q", round.GetRoundIndex()+1, round.GetRoundId(), clipRunes(title, 80))
	}
	err = g.store.mutateConversation(id, func(cur *conversationGuardState) {
		if cur.LastCompactionUnixMs == st.LastCompactionUnixMs {
			cur.HistoryPending = false
		}
	})
	return b.String(), err
}
