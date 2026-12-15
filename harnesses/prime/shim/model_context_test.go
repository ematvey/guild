package main

import (
	"encoding/json"
	"testing"
)

func TestModelContextPreservesMemberText(t *testing.T) {
	tests := []struct {
		api, body, field string
	}{
		{"openai-responses", `{"instructions":"existing","input":"Member message"}`, "input"},
		{"openai-completions", `{"messages":[{"role":"system","content":"existing"},{"role":"user","content":"Member message"}]}`, "messages"},
		{"anthropic-messages", `{"system":[{"type":"text","text":"existing"}],"messages":[{"role":"user","content":"Member message"}]}`, "messages"},
	}
	for _, test := range tests {
		t.Run(test.api, func(t *testing.T) {
			content := quotedFacts(map[string]any{"items": []any{"fixture memory"}})
			result, changed := systemContext([]byte(test.body), test.api, content)
			if !changed {
				t.Fatal("provider request was left unchanged")
			}
			var before, after map[string]json.RawMessage
			if err := json.Unmarshal([]byte(test.body), &before); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(result, &after); err != nil {
				t.Fatal(err)
			}
			if test.api == "openai-completions" {
				var messages []map[string]string
				if err := json.Unmarshal(after[test.field], &messages); err != nil {
					t.Fatal(err)
				}
				if messages[0]["content"] != "existing\n\n"+content || messages[1]["content"] != "Member message" {
					t.Fatal("system context and Member text must remain separate")
				}
				return
			}
			if string(before[test.field]) != string(after[test.field]) {
				t.Fatal("Member payload changed")
			}
			if test.api == "openai-responses" {
				var instructions string
				if err := json.Unmarshal(after["instructions"], &instructions); err != nil || instructions != "existing\n\n"+content {
					t.Fatalf("unexpected instructions: %q (%v)", instructions, err)
				}
			} else {
				var system []map[string]string
				if err := json.Unmarshal(after["system"], &system); err != nil || len(system) != 2 || system[1]["text"] != content {
					t.Fatalf("unexpected Anthropic system blocks: %v (%v)", system, err)
				}
			}
		})
	}
}
