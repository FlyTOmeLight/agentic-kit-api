package agent

import (
	"errors"
	"math"
	"testing"
)

func TestValidateAgentPrompt(t *testing.T) {
	const artifact = "artifact://tenant/projects/project/artifacts/prompt/p"
	const shared = "artifact://tenant/artifacts/prompt/p"
	for _, tc := range []struct {
		name   string
		prompt *PromptSpec
		valid  bool
	}{
		{name: "missing"},
		{name: "empty", prompt: &PromptSpec{}},
		{name: "both modes", prompt: &PromptSpec{Inline: "hello", ArtifactURI: artifact + "/versions/v1"}},
		{name: "inline with defaults", prompt: &PromptSpec{Inline: "hello", Defaults: map[string]any{"key": "value"}}},
		{name: "inline", prompt: &PromptSpec{Inline: "hello"}, valid: true},
		{name: "version", prompt: &PromptSpec{
			ArtifactURI: artifact + "/versions/v1",
			Defaults:    map[string]any{"one": 1, "two": true, "three": []any{"a", "b"}, "four": []string{"c"}},
		}, valid: true},
		{name: "latest", prompt: &PromptSpec{ArtifactURI: artifact + "/aliases/latest"}},
		{name: "custom alias", prompt: &PromptSpec{ArtifactURI: artifact + "/aliases/custom"}},
		{name: "production", prompt: &PromptSpec{ArtifactURI: artifact + "/aliases/production"}, valid: true},
		{name: "preview", prompt: &PromptSpec{ArtifactURI: artifact + "/aliases/preview"}, valid: true},
		{name: "staging", prompt: &PromptSpec{ArtifactURI: artifact + "/aliases/staging"}, valid: true},
		{name: "tenant version", prompt: &PromptSpec{ArtifactURI: shared + "/versions/v1"}, valid: true},
		{name: "tenant production", prompt: &PromptSpec{ArtifactURI: shared + "/aliases/production"}, valid: true},
		{name: "tenant preview", prompt: &PromptSpec{ArtifactURI: shared + "/aliases/preview"}, valid: true},
		{name: "tenant staging", prompt: &PromptSpec{ArtifactURI: shared + "/aliases/staging"}, valid: true},
		{name: "tenant latest", prompt: &PromptSpec{ArtifactURI: shared + "/aliases/latest"}},
		{name: "wrong artifact type", prompt: &PromptSpec{ArtifactURI: "artifact://tenant/projects/project/artifacts/agent/p/versions/v1"}},
		{name: "object default", prompt: &PromptSpec{ArtifactURI: artifact + "/versions/v1", Defaults: map[string]any{"bad": map[string]any{}}}},
		{name: "mixed array default", prompt: &PromptSpec{ArtifactURI: artifact + "/versions/v1", Defaults: map[string]any{"bad": []any{"a", 1}}}},
		{name: "nonfinite default", prompt: &PromptSpec{ArtifactURI: artifact + "/versions/v1", Defaults: map[string]any{"bad": math.NaN()}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := AgentConfig{
				Model:    ModelSpec{Name: "test", BaseURL: "https://model.test/v1"},
				MaxTurns: 5,
			}
			config.Prompt = tc.prompt
			want := error(ErrInvalidConfig)
			if tc.valid {
				want = nil
			}
			if err := ValidateAgentConfig(config); !errors.Is(err, want) {
				t.Fatalf("validation = %v, want %v", err, want)
			}
			if tc.prompt != nil {
				config.Prompt = &PromptSpec{Inline: "parent"}
				config.SubAgents = []SubAgentSpec{
					{Name: "review", Description: "Review", AgentID: "sub", Prompt: tc.prompt},
				}
				if err := ValidateAgentConfig(config); !errors.Is(err, want) {
					t.Fatalf("sub-agent validation = %v, want %v", err, want)
				}
			}
		})
	}
}

func TestClonePromptDefaults(t *testing.T) {
	original := &PromptSpec{Defaults: map[string]any{"typed": []string{"one"}, "json": []any{"two"}}}
	clone := ClonePromptSpec(original)
	clone.Defaults["typed"].([]string)[0] = "changed"
	clone.Defaults["json"].([]any)[0] = "changed"
	clone.Defaults["other"] = true
	if original.Defaults["typed"].([]string)[0] != "one" ||
		original.Defaults["json"].([]any)[0] != "two" || len(original.Defaults) != 2 {
		t.Fatalf("clone modified source defaults: %+v", original.Defaults)
	}
}

func TestDecodeStoredConfigLegacySystemPrompt(t *testing.T) {
	legacy := []byte(
		`{"systemPrompt":"Legacy instructions.","model":{"name":"m","baseURL":"https://model.test/v1"},"maxTurns":3}`,
	)
	cfg, err := DecodeStoredConfig(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Prompt == nil || cfg.Prompt.Inline != "Legacy instructions." {
		t.Fatalf("unexpected decoded prompt: %+v", cfg.Prompt)
	}
	if err := ValidateAgentConfig(cfg); err != nil {
		t.Fatalf("legacy decoded config failed validation: %v", err)
	}

	modern := []byte(
		`{"systemPrompt":"Ignored","prompt":{"inline":"Modern."},"model":{"name":"m","baseURL":"https://model.test/v1"},"maxTurns":3}`,
	)
	cfg, err = DecodeStoredConfig(modern)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Prompt == nil || cfg.Prompt.Inline != "Modern." {
		t.Fatalf("explicit prompt should win over systemPrompt: %+v", cfg.Prompt)
	}

	emptyPrompt := []byte(
		`{"systemPrompt":"Ignored","prompt":{},"model":{"name":"m","baseURL":"https://model.test/v1"},"maxTurns":3}`,
	)
	cfg, err = DecodeStoredConfig(emptyPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgentConfig(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected invalid config for explicit empty prompt, got %v", err)
	}
}
