package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"vantaloom.dev/sdk/go/contextguardian"
)

func testGuardian(t *testing.T) *guardian {
	t.Helper()
	store, err := openGuardianStore(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	return &guardian{store: store}
}

func fact(conv string, used, window uint64, compactAt int64) contextguardian.UsageFact {
	return contextguardian.UsageFact{
		ConversationID:       conv,
		RuntimeID:            "vantaloom",
		BaseRuntimeID:        "vantaloom",
		UsedTokens:           used,
		WindowTokens:         window,
		LastCompactionUnixMs: compactAt,
	}
}

func TestPolicySoftReminderOnceAndRuntimeFilter(t *testing.T) {
	g := testGuardian(t)
	d := g.evaluateFact(fact("c1", 160_000, 200_000, 0), false)
	if d.ReminderText == "" {
		t.Fatal("80% measured usage should produce the one-shot soft reminder")
	}
	if again := g.evaluateFact(fact("c1", 162_000, 200_000, 0), false); again.ReminderText != "" {
		t.Fatal("soft reminder must not repeat before a new compaction")
	}
	other := fact("c2", 190_000, 200_000, 0)
	other.RuntimeID = "claude-code"
	other.BaseRuntimeID = "claude-code"
	if d := g.evaluateFact(other, false); d.ReminderText != "" {
		t.Fatal("non-VM/pi runtimes are outside this plugin's scope")
	}
}

func TestPolicyPostCompactionRearmRequiresTwentyPercentWindowGrowth(t *testing.T) {
	g := testGuardian(t)
	compactAt := int64(123456)
	if d := g.evaluateFact(fact("c1", 150_000, 250_000, compactAt), false); d.ReminderText != "" {
		t.Fatal("first real post-compaction measurement is only the baseline")
	}
	// 15k over a 150k baseline is below the 50k (20% window) rearm growth, even when absolute usage crosses 80%.
	if d := g.evaluateFact(fact("c1", 165_000, 250_000, compactAt), false); d.ReminderText != "" {
		t.Fatal("guard must suppress reminders until usage grows by 20% of the window after compaction")
	}
	if d := g.evaluateFact(fact("c1", 200_000, 250_000, compactAt), false); d.ReminderText == "" {
		t.Fatal("once growth reaches 20% of the window the guard must re-arm policy")
	}
}

func TestNormalizeLeadsDedupesAndKeepsRecencyOrder(t *testing.T) {
	leads := normalizeLeads([]contextguardian.FileLead{
		{Path: "a.go", LastIndex: 3, LastOp: "edit"},
		{Path: "b.go", LastIndex: 9, LastOp: "read"},
		{Path: "a.go", LastIndex: 3, LastOp: "edit"},
	})
	if len(leads) != 2 || leads[0].Path != "b.go" || leads[1].Path != "a.go" {
		t.Fatalf("unexpected leads: %+v", leads)
	}
}

func TestFailedSaveKeepsPreviousSettingsAndReminder(t *testing.T) {
	g := testGuardian(t)
	original := g.store.path
	g.store.path = filepath.Join(t.TempDir(), "missing", "state.json")
	if err := g.updateSettings(guardianSettings{Disabled: true}); err == nil || g.store.settings().Disabled {
		t.Fatal("failed save changed active settings")
	}
	usage := fact("session", 80, 100, 0)
	if d := g.evaluateFact(usage, false); !strings.Contains(d.ReminderText, "保存上下文守护状态失败") {
		t.Fatalf("missing error: %v", d)
	}
	g.store.path = original
	if d := g.evaluateFact(usage, false); !strings.Contains(d.ReminderText, "80%") {
		t.Fatalf("lost reminder after write failure: %v", d)
	}
}

func TestGrowthAfterSuccessfulCompactionReleasesOldCooldown(t *testing.T) {
	g := testGuardian(t)
	started := nowMs() - 50_000
	if err := g.store.mutateConversation("qa", func(st *conversationGuardState) {
		st.LastHardRequestUnixMs = started
		st.Guarded = true
	}); err != nil {
		t.Fatal(err)
	}
	// The first measurement sets the baseline. Avoid issuing another request
	// for small changes, even when the absolute occupancy is already high.
	for _, used := range []uint64{41828, 44000, 50627} {
		g.evaluateFact(fact("qa", used, 44000, started+23000), false)
		st := g.store.disk.Conversations["qa"]
		if !st.Guarded || st.LastHardRequestUnixMs != started {
			t.Fatalf("early retry: %+v", st)
		}
	}
	g.evaluateFact(fact("qa", 56255, 44000, started+23000), false)
	st := g.store.disk.Conversations["qa"]
	if st.Guarded || st.LastHardRequestUnixMs != 0 {
		t.Fatalf("prior successful request blocked new usage: %+v", st)
	}
}

func TestGrowthKeepsCooldownForNewerOrFailedRequests(t *testing.T) {
	for _, tc := range []struct {
		name      string
		offset    int64
		lastError string
	}{
		{"newer", 1000, ""},
		{"failed", -1000, "failed"},
		{"newer failure", 1000, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGuardian(t)
			completed := nowMs() - 10_000
			started := completed + tc.offset
			if err := g.store.mutateConversation("qa", func(st *conversationGuardState) {
				st.LastCompactionUnixMs = completed
				st.Guarded = true
				st.BaselineUsed = 41828
				st.LastHardRequestUnixMs = started
				st.LastError = tc.lastError
				st.ErrorReported = tc.lastError != ""
			}); err != nil {
				t.Fatal(err)
			}
			g.evaluateFact(fact("qa", 56255, 44000, completed), false)
			st := g.store.disk.Conversations["qa"]
			if st.Guarded || st.LastHardRequestUnixMs != started {
				t.Fatalf("lost request cooldown: %+v", st)
			}
		})
	}
}

func TestOnlyWaitForBusyTurns(t *testing.T) {
	const legacy = "会话正在运行中，请等待本轮完成后再压缩上下文"
	for _, tc := range []struct {
		reason, message string
		want            bool
	}{
		{"session-busy", "busy", true}, {"", legacy, true}, {"history-small", legacy, false},
		{"", "暂时没有足够的旧消息可压缩。", false}, {"", "会话尚未绑定智能体", false},
	} {
		e := connect.NewError(connect.CodeFailedPrecondition, errors.New(tc.message))
		e.Meta().Set("Vantaloom-Compaction-Reason", tc.reason)
		if waitingForTurn(e) != tc.want {
			t.Errorf("reason %q: %v", tc.reason, e)
		}
	}
	if waitingForTurn(connect.NewError(connect.CodeInternal, errors.New(legacy))) || waitingForTurn(errors.New(legacy)) {
		t.Fatal("unexpected retry")
	}
}
