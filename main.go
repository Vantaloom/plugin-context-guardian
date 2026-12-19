// Binary plugin-context-guardian (`official.context-guardian`) is the detachable market plugin owning
// context-window policy for Vantaloom Agent and pi. acp-host supplies measured facts through a generic seam;
// this plugin decides when to remind, when to compact, and which files JEV selects for post-compaction rereads.
package main

import (
	"context"
	"encoding/json"
	"net/http"

	"connectrpc.com/connect"
	"vantaloom.dev/proto/gen/vantaloom/harness/v1/harnessv1connect"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1/acp_hostv1connect"
	"vantaloom.dev/sdk/go/contextguardian"
	"vantaloom.dev/sdk/go/plugin"
	"vantaloom.dev/sdk/go/transport"
)

func main() {
	plugin.Run("official.context-guardian", func(env plugin.RuntimeEnv, scope *plugin.Scope, mux *http.ServeMux) error {
		g, err := newGuardian(env, scope)
		if err != nil {
			return err
		}

		mux.HandleFunc("POST "+contextguardian.EvaluatePath, func(w http.ResponseWriter, r *http.Request) {
			var fact contextguardian.UsageFact
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&fact); err != nil {
				http.Error(w, "invalid usage fact: "+err.Error(), http.StatusBadRequest)
				return
			}
			decision := g.evaluateFact(fact, true)
			writeJSON(w, decision)
		})

		mux.HandleFunc("POST "+contextguardian.RereadPath, func(w http.ResponseWriter, r *http.Request) {
			var req contextguardian.RereadRequest
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
				http.Error(w, "invalid reread request: "+err.Error(), http.StatusBadRequest)
				return
			}
			paths, err := g.selectRereadFiles(r.Context(), req)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			writeJSON(w, contextguardian.RereadResponse{Paths: paths})
		})

		mux.HandleFunc("GET /official.context-guardian/api/status", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, g.status(r.Context()))
		})
		mux.HandleFunc("GET /official.context-guardian/api/settings", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, g.settingsSnapshot())
		})
		mux.HandleFunc("POST /official.context-guardian/api/settings", func(w http.ResponseWriter, r *http.Request) {
			var patch guardianSettings
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&patch); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := g.updateSettings(patch); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(w, g.settingsSnapshot())
		})

		path, handler := acp_hostv1connect.NewAgentTurnContextServiceHandler(g, transport.DefaultHandlerOptions()...)
		mux.Handle(path, handler)
		toolPath, tools := harnessv1connect.NewHarnessCapabilityServiceHandler(g, transport.DefaultHandlerOptions()...)
		mux.Handle(toolPath, tools)
		return nil
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// ProvideTurnContext is the existing generic host seam used at turn start. It only returns text when policy has a
// one-shot reminder due; stable fingerprinted context is intentionally absent because usage changes every turn.
func (g *guardian) ProvideTurnContext(
	ctx context.Context,
	req *connect.Request[acphostv1.ProvideTurnContextRequest],
) (*connect.Response[acphostv1.ProvideTurnContextResponse], error) {
	fact, ok, err := g.factFromConversation(ctx, req.Msg.GetConversationId(), req.Msg.GetRuntimeId(), req.Msg.GetBaseRuntimeId())
	if err != nil {
		return nil, err
	}
	if !ok {
		return connect.NewResponse(&acphostv1.ProvideTurnContextResponse{}), nil
	}
	decision := g.evaluateFact(fact, true)
	if text, err := g.historyNotice(ctx, fact.ConversationID); err != nil {
		decision.ReminderText += "\n读取压缩历史失败：" + err.Error()
	} else if text != "" {
		decision.ReminderText += "\n" + text
	}
	return connect.NewResponse(&acphostv1.ProvideTurnContextResponse{TurnText: decision.ReminderText}), nil
}
