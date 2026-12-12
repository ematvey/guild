package harnesspb_test

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"guild.dev/server/pkg/harnesspb"
)

func TestHarnessServiceDescriptorAndRoundTrip(t *testing.T) {
	desc := harnesspb.HarnessService_ServiceDesc
	if desc.ServiceName != "guild.harness.v1.HarnessService" {
		t.Fatalf("unexpected service name: %q", desc.ServiceName)
	}
	if len(desc.Methods) != 2 {
		t.Fatalf("expected 2 unary methods (GetCapabilities, ConfigureSession), got %d", len(desc.Methods))
	}
	if len(desc.Streams) != 2 {
		t.Fatalf("expected 2 streaming methods (RunTurn, ResumeStream), got %d", len(desc.Streams))
	}

	orig := &harnesspb.ServerFrame{
		Seq:       42,
		TurnId:    "turn-123",
		EmittedAt: timestamppb.Now(),
		Event: &harnesspb.ServerFrame_ApprovalRequest{
			ApprovalRequest: &harnesspb.ApprovalRequest{
				ApprovalId:    "apr-1",
				CallId:        "call-1",
				ToolName:      "project_exec",
				ServerName:    "guild-machine",
				ArgumentsJson: `{"cmd":"go test ./..."}`,
				Reason:        "shell_exec",
			},
		},
	}

	wire, err := proto.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal ServerFrame: %v", err)
	}
	var decoded harnesspb.ServerFrame
	if err := proto.Unmarshal(wire, &decoded); err != nil {
		t.Fatalf("unmarshal ServerFrame: %v", err)
	}
	if !proto.Equal(orig, &decoded) {
		t.Fatalf("round-trip mismatch:\n got: %v\nwant: %v", &decoded, orig)
	}
}
