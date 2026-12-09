package main

import "testing"

// Every mona tool only reads the public MoNA API. If a tool loses these
// annotations, MCP clients that honour them start asking for confirmation
// before each search (mcp-go's defaults are readOnlyHint=false and
// destructiveHint=true).
func TestEveryToolIsAnnotatedReadOnly(t *testing.T) {
	s := newServer(&Tools{client: NewMonaClient()}, "test")
	tools := s.ListTools()
	if len(tools) != 5 {
		t.Fatalf("expected 5 tools, got %d", len(tools))
	}
	for name, st := range tools {
		a := st.Tool.Annotations
		if a.ReadOnlyHint == nil || !*a.ReadOnlyHint {
			t.Errorf("%s: readOnlyHint must be true", name)
		}
		if a.DestructiveHint == nil || *a.DestructiveHint {
			t.Errorf("%s: destructiveHint must be false", name)
		}
		if a.IdempotentHint == nil || !*a.IdempotentHint {
			t.Errorf("%s: idempotentHint must be true", name)
		}
	}
}
