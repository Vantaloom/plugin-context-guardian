package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	jevv1 "vantaloom.dev/proto/gen/vantaloom/plugins/jev/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/jev/v1/jevv1connect"
	mgv1 "vantaloom.dev/proto/gen/vantaloom/plugins/model_gateway/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/model_gateway/v1/model_gatewayv1connect"
	"vantaloom.dev/sdk/go/contextguardian"
)

const rereadStateContext = "A long coding-assistant conversation has just been compacted to free up context. " +
	"The summary preserves facts, but it cannot contain the current bytes of every file. " +
	"You are shown the compacted conversation transcript and the files the assistant read or edited before compaction. " +
	"Each question asks whether the assistant must re-read that file's current contents before continuing, because the next step depends on those exact bytes. " +
	"Re-reading one file costs one tool call; failing to re-read a file that will be edited can corrupt the user's work. Judge each file independently."

func (g *guardian) selectRereadFiles(ctx context.Context, req contextguardian.RereadRequest) ([]string, error) {
	leads := normalizeLeads(req.Files)
	if len(leads) == 0 {
		return nil, nil
	}
	settings := g.store.settings()
	if settings.Disabled || req.RuntimeID != "vantaloom" {
		return nil, nil
	}
	if len(leads) > 24 {
		leads = leads[:24]
	}

	jevCli := jevv1connect.NewJevServiceClient(g.env.CapabilityClient("jev"), strings.TrimRight(g.env.KernelURL, "/"))
	setRes, err := jevCli.GetJevSettings(ctx, connect.NewRequest(&jevv1.GetJevSettingsRequest{}))
	if err != nil {
		return nil, fmt.Errorf("read JEV settings failed: %w", err)
	}
	channelModel := strings.TrimSpace(setRes.Msg.GetSettings().GetChannelModel())
	if channelModel == "" {
		return nil, fmt.Errorf("上下文守护需要 JEV 判定要重读的文件。请在 JEV 判据设置中选择渠道和模型，再重新压缩。 / Select a channel and model in JEV settings before retrying compaction.")
	}
	if setRes.Msg.GetSettings().GetDisabled() {
		return nil, fmt.Errorf("上下文守护的文件重读需要 JEV。请在 JEV 判据设置中启用服务，再重新压缩。 / Enable JEV before retrying compaction.")
	}

	state := map[string]any{
		"context":    rereadStateContext,
		"transcript": clipRunes(req.Transcript, 16000),
		"files":      leads,
	}
	stateJSON, _ := json.Marshal(state)
	questions := map[string]*mgv1.SystemOneQuestion{}
	for i, lead := range leads {
		id := fmt.Sprintf("reread_f%d", i+1)
		touched := "read"
		if lead.LastOp == "edit" {
			touched = "edited"
		}
		q := fmt.Sprintf(
			"The assistant should re-read %s (%s before compaction, %d reads, %d edits) before continuing: it needs that file's current contents to do the next step correctly",
			lead.Path, touched, lead.Reads, lead.Edits,
		)
		raw, _ := json.Marshal(q)
		questions[id] = &mgv1.SystemOneQuestion{Type: mgv1.SystemOneQuestionType_SYSTEM_ONE_QUESTION_TYPE_NOUL, InstructionsJson: string(raw)}
	}

	gwCli := model_gatewayv1connect.NewModelGatewayServiceClient(g.env.CapabilityClient("model-gateway"), strings.TrimRight(g.env.KernelURL, "/"))
	askCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	res, err := gwCli.EvaluateSystemOne(askCtx, connect.NewRequest(&mgv1.EvaluateSystemOneRequest{
		TimeoutMs: 12_000,
		Payload: &mgv1.SystemOneEvalPayload{
			Model:     channelModel,
			StateJson: string(stateJSON),
			Questions: questions,
		},
	}))
	if err != nil {
		return nil, fmt.Errorf("JEV reread evaluation failed: %w", err)
	}

	type scored struct {
		path string
		p    float64
	}
	minP := float64(settings.RereadMinNoul) / 100
	kept := make([]scored, 0, len(leads))
	for i, lead := range leads {
		id := fmt.Sprintf("reread_f%d", i+1)
		answer := res.Msg.GetAnswers()[id]
		if answer == nil {
			return nil, fmt.Errorf("JEV reread evaluation omitted answer %s; refusing partial selection", id)
		}
		if answer.GetNoul() >= minP {
			kept = append(kept, scored{path: lead.Path, p: answer.GetNoul()})
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].p > kept[j].p })
	maxFiles := int(settings.MaxRereadFiles)
	if len(kept) > maxFiles {
		kept = kept[:maxFiles]
	}
	out := make([]string, 0, len(kept))
	for _, item := range kept {
		out = append(out, item.path)
	}
	return out, nil
}

func normalizeLeads(in []contextguardian.FileLead) []contextguardian.FileLead {
	seen := map[string]bool{}
	out := make([]contextguardian.FileLead, 0, len(in))
	for _, lead := range in {
		lead.Path = strings.TrimSpace(lead.Path)
		if lead.Path == "" || seen[lead.Path] {
			continue
		}
		seen[lead.Path] = true
		if lead.LastOp != "edit" {
			lead.LastOp = "read"
		}
		out = append(out, lead)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastIndex > out[j].LastIndex })
	return out
}

func clipRunes(text string, limit int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit]) + " […]"
}

func (g *guardian) jevStatus(ctx context.Context) (string, string) {
	jevCli := jevv1connect.NewJevServiceClient(g.env.CapabilityClient("jev"), strings.TrimRight(g.env.KernelURL, "/"))
	res, err := jevCli.GetJevStatus(ctx, connect.NewRequest(&jevv1.GetJevStatusRequest{}))
	if err != nil {
		return "unavailable", err.Error()
	}
	return strings.ToLower(strings.TrimPrefix(res.Msg.GetPhase().String(), "JEV_PHASE_")), res.Msg.GetUnavailableReason()
}
