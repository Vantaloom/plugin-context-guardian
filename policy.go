package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1/acp_hostv1connect"
	conversationsv1 "vantaloom.dev/proto/gen/vantaloom/plugins/conversations/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/conversations/v1/conversationsv1connect"
	"vantaloom.dev/sdk/go/contextguardian"
	"vantaloom.dev/sdk/go/plugin"
)

type guardian struct {
	env   plugin.RuntimeEnv
	scope *plugin.Scope
	store *guardianStore

	hostCli          acp_hostv1connect.AcpHostServiceClient
	conversationsCli conversationsv1connect.ConversationsServiceClient

	inflightMu sync.Mutex
	inflight   map[string]bool
}

func newGuardian(env plugin.RuntimeEnv, scope *plugin.Scope) (*guardian, error) {
	store, err := openGuardianStore(env.DataDir)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(env.KernelURL, "/")
	return &guardian{
		env:              env,
		scope:            scope,
		store:            store,
		hostCli:          acp_hostv1connect.NewAcpHostServiceClient(env.CapabilityClient("acp-host"), base),
		conversationsCli: conversationsv1connect.NewConversationsServiceClient(env.CapabilityClient("conversations"), base),
		inflight:         map[string]bool{},
	}, nil
}

func targetRuntime(runtimeID, baseRuntimeID string) bool {
	base := strings.ToLower(strings.TrimSpace(baseRuntimeID))
	if base == "" {
		base = strings.ToLower(strings.TrimSpace(runtimeID))
	}
	return base == "vantaloom" || base == "pi"
}

func (g *guardian) evaluateFact(fact contextguardian.UsageFact, allowAuto bool) contextguardian.Decision {
	settings := g.store.settings()
	if settings.Disabled || !targetRuntime(fact.RuntimeID, fact.BaseRuntimeID) || fact.ConversationID == "" || fact.WindowTokens == 0 || fact.UsedTokens == 0 {
		return contextguardian.Decision{}
	}
	percent := fact.UsedTokens * 100 / fact.WindowTokens
	var reminder string
	var hardDue bool
	err := g.store.mutateConversation(fact.ConversationID, func(st *conversationGuardState) {
		if fact.LastCompactionUnixMs > 0 && fact.LastCompactionUnixMs != st.LastCompactionUnixMs {
			st.LastCompactionUnixMs = fact.LastCompactionUnixMs
			st.Guarded = true
			st.HistoryPending = true
			st.BaselineUsed = 0
			st.SoftReminded = false
			st.LastError = ""
			st.ErrorReported = false
		}
		if st.LastError != "" && !st.ErrorReported {
			st.ErrorReported = true
			reminder = "<vantaloom_context_guardian_error>\n上下文守护自动压缩失败：" + st.LastError + "\n</vantaloom_context_guardian_error>"
			return
		}
		if st.Guarded {
			if st.BaselineUsed == 0 {
				// The first non-zero measurement after compaction is the new baseline, never an occasion to compact again.
				st.BaselineUsed = fact.UsedTokens
				return
			}
			rearmGrowth := fact.WindowTokens / 5
			if rearmGrowth == 0 || fact.UsedTokens < st.BaselineUsed+rearmGrowth {
				return
			}
			// A completed compaction followed by a fresh 20% of the window
			// in new input is a new workload, not a duplicate of the old one.
			// Keep the time guard for failed or newer requests.
			if st.LastHardRequestUnixMs <= st.LastCompactionUnixMs && st.LastError == "" {
				st.LastHardRequestUnixMs = 0
			}
			st.Guarded = false
			st.SoftReminded = false
		}
		if percent >= uint64(settings.HardPercent) {
			hardDue = true
			return
		}
		if percent >= uint64(settings.SoftPercent) && !st.SoftReminded {
			st.SoftReminded = true
			reminder = fmt.Sprintf(
				"<vantaloom_context_guardian>\n上下文实测占用已达 %d%%（%d/%d tokens），剩余约 %d%%。请在当前步骤完成后调用 vantaloom_compact_context 安排压缩，然后结束本轮。达到 %d%% 时会自动安排。\n</vantaloom_context_guardian>",
				percent, fact.UsedTokens, fact.WindowTokens, 100-percent, settings.HardPercent,
			)
		}
	})
	if err == nil && hardDue && allowAuto {
		_, err = g.requestAutoCompaction(fact)
	}
	if err != nil {
		reminder = "<vantaloom_context_guardian_error>保存上下文守护状态失败：" + err.Error() + "</vantaloom_context_guardian_error>"
	}
	return contextguardian.Decision{ReminderText: reminder}
}

// Only an active turn can finish on its own. Insufficient history, missing
// settings and an agent awaiting the next message all need user input.
func waitingForTurn(err error) bool {
	var rpc *connect.Error
	if !errors.As(err, &rpc) || rpc.Code() != connect.CodeFailedPrecondition {
		return false
	}
	if reason := rpc.Meta().Get("Vantaloom-Compaction-Reason"); reason != "" {
		return reason == "session-busy"
	}
	// Older hosts did not send a machine-readable reason.
	return rpc.Message() == "会话正在运行中，请等待本轮完成后再压缩上下文"
}

func (g *guardian) requestAutoCompaction(fact contextguardian.UsageFact) (bool, error) {
	g.inflightMu.Lock()
	if g.inflight[fact.ConversationID] {
		g.inflightMu.Unlock()
		return false, nil
	}
	g.inflight[fact.ConversationID] = true
	g.inflightMu.Unlock()

	started := nowMs()
	tooSoon := false
	err := g.store.mutateConversation(fact.ConversationID, func(st *conversationGuardState) {
		if st.LastHardRequestUnixMs > 0 && started-st.LastHardRequestUnixMs < 2*60*1000 {
			tooSoon = true
			return
		}
		st.LastHardRequestUnixMs = started
	})
	if err != nil || tooSoon {
		g.inflightMu.Lock()
		delete(g.inflight, fact.ConversationID)
		g.inflightMu.Unlock()
		return false, err
	}

	g.scope.Go("context-guardian.auto-compact", func(ctx context.Context) {
		defer func() {
			g.inflightMu.Lock()
			delete(g.inflight, fact.ConversationID)
			g.inflightMu.Unlock()
		}()
		var lastErr error
		for attempt := 0; attempt < 300; attempt++ {
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			if g.store.settings().Disabled {
				cancel()
				return
			}
			request := connect.NewRequest(&acphostv1.CompactSessionRequest{
				ConversationId: fact.ConversationID, RuntimeId: fact.RuntimeID,
			})
			if fact.MeasuredAtUnixMs > 0 {
				request.Header().Set("Vantaloom-Usage-Measured-At", strconv.FormatInt(fact.MeasuredAtUnixMs, 10))
			}
			result, err := g.hostCli.CompactSession(callCtx, request)
			cancel()
			if err == nil && result.Msg.GetCompacted() {
				if err := g.store.mutateConversation(fact.ConversationID, func(st *conversationGuardState) {
					st.HistoryPending = true
					st.Guarded = true
					st.BaselineUsed = result.Msg.GetPostTokens()
					st.SoftReminded = false
					st.LastError = ""
				}); err != nil {
					log.Printf("记录压缩结果失败：%v", err)
				}
				return
			}
			if err == nil {
				err = fmt.Errorf("智能体没有完成压缩")
			}
			lastErr = err
			if !waitingForTurn(err) {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		if lastErr != nil {
			msg := lastErr.Error()
			if err := g.store.mutateConversation(fact.ConversationID, func(st *conversationGuardState) {
				st.ErrorReported = false
				st.LastError = msg
				st.LastErrorAtUnixMs = nowMs()
			}); err != nil {
				log.Printf("记录压缩错误失败：%v", err)
			}
		}
	})
	return true, nil
}

func (g *guardian) factFromConversation(ctx context.Context, convID, runtimeID, baseRuntimeID string) (contextguardian.UsageFact, bool, error) {
	if strings.TrimSpace(convID) == "" || !targetRuntime(runtimeID, baseRuntimeID) {
		return contextguardian.UsageFact{}, false, nil
	}
	res, err := g.conversationsCli.GetConversation(ctx, connect.NewRequest(&conversationsv1.GetConversationRequest{ConversationId: convID}))
	if err != nil {
		return contextguardian.UsageFact{}, false, err
	}
	conv := res.Msg.GetConversation()
	if conv == nil {
		return contextguardian.UsageFact{}, false, nil
	}
	return contextguardian.UsageFact{
		ConversationID:   convID,
		RuntimeID:        runtimeID,
		BaseRuntimeID:    baseRuntimeID,
		UsedTokens:       conv.GetContextUsedTokens(),
		WindowTokens:     conv.GetContextWindowTokens(),
		TurnActive:       true,
		MeasuredAtUnixMs: nowMs(),
	}, true, nil
}

func (g *guardian) settingsSnapshot() guardianSettings { return g.store.settings() }

func (g *guardian) updateSettings(patch guardianSettings) error {
	if patch.SoftPercent > 100 || patch.HardPercent > 100 || patch.RereadMinNoul < 0 || patch.RereadMinNoul > 100 || patch.MaxRereadFiles > 12 {
		return fmt.Errorf("百分比须在 1..100，重读文件数须在 1..12")
	}
	if patch.SoftPercent != 0 && patch.HardPercent != 0 && patch.HardPercent < patch.SoftPercent {
		return fmt.Errorf("自动压缩阈值不能低于提醒阈值")
	}
	return g.store.updateSettings(patch)
}

func (g *guardian) status(ctx context.Context) map[string]any {
	settings := g.store.settings()
	jevPhase, jevReason := g.jevStatus(ctx)
	return map[string]any{
		"available":      true,
		"disabled":       settings.Disabled,
		"softPercent":    settings.SoftPercent,
		"hardPercent":    settings.HardPercent,
		"jevPhase":       jevPhase,
		"jevReason":      jevReason,
		"targetRuntimes": []string{"vantaloom", "pi"},
	}
}
