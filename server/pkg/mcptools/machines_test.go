package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcptools"
)

type fakeTeamMachinesLister struct {
	executors []machines.TeamExecutor
}

func (f *fakeTeamMachinesLister) ListTeamExecutors(_ context.Context, _ string) ([]machines.TeamExecutor, error) {
	return f.executors, nil
}

func TestListMachinesMCPTool(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	pct := 75.0

	lister := &fakeTeamMachinesLister{
		executors: []machines.TeamExecutor{
			{
				MachineID:         "gpu-1",
				OrgID:             "org-1",
				Label:             strPtr("GPU Box 1"),
				DeviceName:        strPtr("gpu-box-1.internal"),
				OS:                strPtr("linux"),
				OSVersion:         strPtr("6.8"),
				Pool:              "ml-gpu",
				MaxConcurrentRuns: 4,
				Telemetry: machines.MachineTelemetry{
					ActiveRuns: 1,
					GPUs: []machines.GPUTelemetry{
						{Index: 0, Name: "NVIDIA RTX 4090", VRAMUsedMiB: 2048, VRAMTotalMiB: 24576, UtilPct: 12},
					},
				},
				Harnesses: []machines.HarnessHealth{
					{
						Harness:      "pi",
						DisplayName:  "Pi",
						Installed:    true,
						Status:       machines.HarnessStatusHealthy,
						Models:       []string{"pi-default", "pi-fast"},
						RemainingPct: &pct,
					},
				},
			},
			{
				MachineID:         "cpu-1",
				OrgID:             "org-1",
				Label:             strPtr("Build Box"),
				DeviceName:        strPtr("build-box.internal"),
				OS:                strPtr("darwin"),
				Pool:              "eng-cpu",
				MaxConcurrentRuns: 2,
				Harnesses: []machines.HarnessHealth{
					{
						Harness:   "claude",
						Installed: true,
						Status:    machines.HarnessStatusExpired,
						Error:     "auth expired",
					},
				},
			},
		},
	}

	onlineSet := map[string]bool{"gpu-1": true, "cpu-1": false}
	h := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(_ *http.Request) (*mcptools.ActorIdentity, error) {
			return &mcptools.ActorIdentity{
				OrgID:  "org-1",
				UserID: "user-1",
				Role:   "member",
			}, nil
		}),
	}).WithMachines(lister, func(id string) bool { return onlineSet[id] })

	callRPC := func(method string, params map[string]any) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  method,
			"params":  params,
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools", bytes.NewReader(body))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", method, rec.Code, rec.Body.String())
		}
		var resp struct {
			Result map[string]any `json:"result"`
			Error  any            `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode rpc response: %v", err)
		}
		if resp.Error != nil {
			t.Fatalf("%s returned rpc error: %+v", method, resp.Error)
		}
		return resp.Result
	}

	// 1. Verify list_machines appears in tools/list.
	listRes := callRPC("tools/list", nil)
	toolsRaw, _ := json.Marshal(listRes["tools"])
	if !bytes.Contains(toolsRaw, []byte(`"list_machines"`)) {
		t.Fatalf("expected list_machines in tools/list, got %s", string(toolsRaw))
	}

	// 2. Call list_machines with no filters -> returns both machines with status, GPUs, and harnesses.
	callRes := callRPC("tools/call", map[string]any{
		"name":      "list_machines",
		"arguments": map[string]any{},
	})
	contentSlice, _ := callRes["content"].([]any)
	if len(contentSlice) == 0 {
		t.Fatalf("expected content in tools/call result: %+v", callRes)
	}
	textJSON, _ := contentSlice[0].(map[string]any)["text"].(string)
	var payload struct {
		Count    int `json:"count"`
		Machines []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Hostname string `json:"hostname"`
			Pool     string `json:"pool"`
			Status   string `json:"status"`
			Online   bool   `json:"online"`
			OS       string `json:"os"`
			GPUs     []struct {
				Name string `json:"name"`
			} `json:"gpus"`
			Harnesses []struct {
				Name        string `json:"name"`
				Status      string `json:"status"`
				Healthy     bool   `json:"healthy"`
				ModelsCount int    `json:"models_count"`
			} `json:"harnesses"`
		} `json:"machines"`
	}
	if err := json.Unmarshal([]byte(textJSON), &payload); err != nil {
		t.Fatalf("decode list_machines payload: %v (raw=%s)", err, textJSON)
	}
	if payload.Count != 2 || len(payload.Machines) != 2 {
		t.Fatalf("expected 2 machines, got %+v", payload)
	}
	m0 := payload.Machines[0]
	if m0.ID != "gpu-1" || m0.Name != "GPU Box 1" || m0.Hostname != "gpu-box-1.internal" || m0.Status != "online" || !m0.Online || m0.OS != "linux" || m0.Pool != "ml-gpu" {
		t.Fatalf("unexpected machine[0]: %+v", m0)
	}
	if len(m0.GPUs) != 1 || m0.GPUs[0].Name != "NVIDIA RTX 4090" {
		t.Fatalf("unexpected GPUs on machine[0]: %+v", m0.GPUs)
	}
	if len(m0.Harnesses) != 1 || m0.Harnesses[0].Name != "pi" || !m0.Harnesses[0].Healthy || m0.Harnesses[0].ModelsCount != 2 {
		t.Fatalf("unexpected harnesses on machine[0]: %+v", m0.Harnesses)
	}
	m1 := payload.Machines[1]
	if m1.ID != "cpu-1" || m1.Status != "offline" || m1.Online || len(m1.Harnesses) != 1 || m1.Harnesses[0].Healthy {
		t.Fatalf("unexpected machine[1]: %+v", m1)
	}

	// 3. Filter by status=online & harness=pi -> returns only gpu-1.
	filteredRes := callRPC("tools/call", map[string]any{
		"name":      "list_machines",
		"arguments": map[string]any{"status": "online", "harness": "pi"},
	})
	filteredText, _ := filteredRes["content"].([]any)[0].(map[string]any)["text"].(string)
	var filteredPayload struct {
		Count    int `json:"count"`
		Machines []struct {
			ID string `json:"id"`
		} `json:"machines"`
	}
	if err := json.Unmarshal([]byte(filteredText), &filteredPayload); err != nil {
		t.Fatalf("decode filtered payload: %v", err)
	}
	if filteredPayload.Count != 1 || filteredPayload.Machines[0].ID != "gpu-1" {
		t.Fatalf("expected only gpu-1 after filter, got %+v", filteredPayload)
	}
}
