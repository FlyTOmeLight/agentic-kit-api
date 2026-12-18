package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestContextPolicyVersion(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{input: "", want: "context-v4"},
		{input: "context-v4", want: "context-v4"},
		{input: "context-v5", want: "context-v5"},
		{input: "context-v6", want: ""},
		{input: " context-v5", want: ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			cfg := Service{Context: ContextConfig{PolicyVersion: tc.input}}
			got, err := cfg.ResolveContextPolicyVersion()
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("ResolveContextPolicyVersion(%q) = %q, %v", tc.input, got, err)
			}
			if tc.want == "" {
				if err := cfg.ValidateAPI(); err == nil ||
					!strings.Contains(err.Error(), "Context.PolicyVersion") {
					t.Fatalf("API startup accepted invalid policy: %v", err)
				}
			}
		})
	}
}

func TestShippedContextPolicyVersion(t *testing.T) {
	clearEnv(t, "CONTEXT_POLICY_VERSION")
	for _, want := range []string{"context-v4", "context-v5"} {
		if want == "context-v5" {
			t.Setenv("CONTEXT_POLICY_VERSION", want)
		}
		cfg, err := Load(filepath.Join("..", "..", "conf", "server", "config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := cfg.ResolveContextPolicyVersion(); err != nil || got != want {
			t.Fatalf("shipped config resolved %q, %v, want %q", got, err, want)
		}
	}
}
