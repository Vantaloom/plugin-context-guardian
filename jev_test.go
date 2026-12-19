package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	jev "vantaloom.dev/proto/gen/vantaloom/plugins/jev/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/jev/v1/jevv1connect"
	mg "vantaloom.dev/proto/gen/vantaloom/plugins/model_gateway/v1"
	"vantaloom.dev/proto/gen/vantaloom/plugins/model_gateway/v1/model_gatewayv1connect"
	"vantaloom.dev/sdk/go/contextguardian"
	"vantaloom.dev/sdk/go/plugin"
)

type rereadFixture struct {
	jevv1connect.UnimplementedJevServiceHandler
	model_gatewayv1connect.UnimplementedModelGatewayServiceHandler
	t *testing.T
}

func (f rereadFixture) GetJevSettings(context.Context, *connect.Request[jev.GetJevSettingsRequest]) (*connect.Response[jev.GetJevSettingsResponse], error) {
	return connect.NewResponse(&jev.GetJevSettingsResponse{Settings: &jev.JevSettings{ChannelModel: "local/jev"}}), nil
}

func (f rereadFixture) EvaluateSystemOne(_ context.Context, req *connect.Request[mg.EvaluateSystemOneRequest]) (*connect.Response[mg.EvaluateSystemOneResponse], error) {
	p := req.Msg.GetPayload()
	if p.GetModel() != "local/jev" || !strings.Contains(p.GetStateJson(), "main.go") {
		f.t.Error("expected configured JEV model and history")
	}
	return connect.NewResponse(&mg.EvaluateSystemOneResponse{Answers: map[string]*mg.SystemOneAnswer{
		"reread_f1": {Noul: 0.55},
		"reread_f2": {Noul: 0.98},
		"reread_f3": {Noul: 0.1},
	}}), nil
}

func TestRereadUsesConfiguredJevForVMOnly(t *testing.T) {
	g := testGuardian(t)
	req := contextguardian.RereadRequest{RuntimeID: "pi", Files: []contextguardian.FileLead{
		{Path: "main.go", LastIndex: 3}, {Path: "api.go", LastIndex: 2}, {Path: "docs.md", LastIndex: 1},
	}}
	if paths, err := g.selectRereadFiles(t.Context(), req); err != nil || len(paths) != 0 {
		t.Fatalf("Pi attempted reread: %v %v", paths, err)
	}
	mux := http.NewServeMux()
	f := rereadFixture{t: t}
	mux.Handle(jevv1connect.NewJevServiceHandler(f))
	mux.Handle(model_gatewayv1connect.NewModelGatewayServiceHandler(f))
	server := httptest.NewServer(mux)
	defer server.Close()
	g.env = plugin.RuntimeEnv{KernelURL: server.URL, BaseClient: server.Client()}
	req.RuntimeID = "vantaloom"
	paths, err := g.selectRereadFiles(t.Context(), req)
	if err != nil || !slices.Equal(paths, []string{"api.go", "main.go"}) {
		t.Fatalf("selection = %v, err=%v", paths, err)
	}
	req.Files = append(req.Files, contextguardian.FileLead{Path: "another.go"})
	if _, err = g.selectRereadFiles(t.Context(), req); err == nil || !strings.Contains(err.Error(), "reread_f4") {
		t.Fatalf("expected omission error, got %v", err)
	}
}
