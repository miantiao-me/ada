package ada

import (
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

func BenchmarkPromptTools(b *testing.B) {
	k := new(Kernel)
	s := Scope{state: &scopeState{}, pluginSnapshot: &pluginSet{}, Config: Config{SubagentDepth: 1, BashTimeout: 120000, CodemodeMemory: 64, CodemodeTimeout: 60000}}
	for _, p := range builtinProfiles {
		s.pluginSnapshot.profiles = append(s.pluginSnapshot.profiles, registeredAgentProfile{AgentProfile: p})
	}
	want := len(official().eager)
	b.ReportAllocs()
	for b.Loop() {
		if tools := k.tools(b.Context(), s); len(tools) != want {
			b.Fatalf("prompt tools = %d, want %d", len(tools), want)
		}
	}
}

func BenchmarkProviderRequest(b *testing.B) {
	for _, tc := range []struct {
		name  string
		count int
		block wire.Block
	}{
		{"Text", 1, wire.Block{Type: "text", Text: "Hello"}},
		{"History", 1000, wire.Block{Type: "text", Text: "hello"}},
		{"Tool", 100, wire.Block{Type: "tool_use", Name: "read", ID: "call", Input: wire.Object{"path": "notes.txt"}}},
		{"Result", 100, wire.ToolResultBlock("call", "line 1", false, nil)},
		{"Image", 1, wire.Block{Type: "image", Source: wire.Object{"type": "base64", "media_type": "image/png", "data": strings.Repeat("YWJj", 1<<18)}}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r := wire.ProviderRequest{API: "anthropic"}
			role := "user"
			if tc.block.Type == "tool_use" {
				role = "assistant"
			}
			for range tc.count {
				r.Messages = append(r.Messages, wire.Message{Role: role, Content: []wire.Block{tc.block}})
			}
			b.ReportAllocs()
			for b.Loop() {
				plan, err := wire.EncodeProvider(b.Context(), r)
				if err != nil || len(wire.Arr(plan.Body["messages"])) != tc.count {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCodemode(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		vm, err := plane.NewIsolate(64)
		if err != nil {
			b.Fatal(err)
		}
		_, err = vm.Code(b.Context(), "return 42", time.Second, nil)
		vm.Close()
		if err != nil {
			b.Fatal(err)
		}
	}
}
