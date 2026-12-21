package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRemapSandboxPath(t *testing.T) {
	assert.Equal(t, "main.go", RemapSandboxPath("main.go"))
	assert.Equal(t, "/tmp/test.md", RemapSandboxPath("/tmp/test.md"))
	assert.Equal(t, "/tmp/dir/file.go", RemapSandboxPath("/tmp/dir/file.go"))
	assert.Equal(t, "src/app.ts", RemapSandboxPath("src/app.ts"))
	assert.Equal(t, "", RemapSandboxPath(""))
	assert.Equal(t, "/tmp/space.txt", RemapSandboxPath("  /tmp/space.txt  "))
}

func TestSplitModelVariant(t *testing.T) {
	tests := []struct {
		input       string
		wantBase    string
		wantVariant string
	}{
		{"zai-coding-plan/glm-5.3/low", "zai-coding-plan/glm-5.3", "low"},
		{"opencode/claude-sonnet-4-6/high", "opencode/claude-sonnet-4-6", "high"},
		{"zai-coding-plan/glm-5.3", "zai-coding-plan/glm-5.3", ""},
		{"deepseek-chat", "deepseek-chat", ""},
		{"openrouter/deepseek/deepseek-chat", "openrouter/deepseek/deepseek-chat", ""},
		{"zai-coding-plan/glm-5.3/garbage", "zai-coding-plan/glm-5.3/garbage", ""},
		{"", "", ""},
		{"claude-3-5-sonnet/MINIMAL", "claude-3-5-sonnet", "minimal"},
		{"glm-5.3/max", "glm-5.3", "max"},
		{"deepseek-v4-flash/xhigh", "deepseek-v4-flash", "xhigh"},
	}

	for _, tt := range tests {
		base, variant := SplitModelVariant(tt.input)
		assert.Equal(t, tt.wantBase, base, "input: %s", tt.input)
		assert.Equal(t, tt.wantVariant, variant, "input: %s", tt.input)
	}
}

func TestLookupContextWindow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		model     string
		wantLimit int
		wantKnown bool
	}{
		// AGY Models
		{"agy claude opus 5.5", "claude-opus-5-5", 256000, true},
		{"agy claude sonnet 5.5", "claude-sonnet-5-5", 256000, true},
		{"agy claude sonnet 5.5 with slash variant", "claude-sonnet-5-5/high", 256000, true},
		{"agy gemini 4 carbon", "gemini-4-carbon", 1048576, true},
		{"agy gemini 4 neon", "gemini-4-neon", 1048576, true},
		{"agy gemini 4 hydrogen", "gemini-4-hydrogen", 1048576, true},
		{"agy gemini helium", "gemini-helium", 1048576, true},

		// Claude Aliases
		{"claude alias", "claude", 1048576, true},
		{"claude fable", "fable", 1048576, true},
		{"claude opus", "opus", 1048576, true},
		{"claude sonnet", "sonnet", 1048576, true},
		{"claude haiku with variant", "haiku/low", 1048576, true},

		// Unlisted / Removed models (Soft-pass fallback to 1M default)
		{"removed opencode big pickle", "opencode/big-pickle", DefaultContextWindow, false},
		{"claude opus 4.6 without thinking", "claude-opus-4-6", DefaultContextWindow, false},
		{"unknown gpt-4o", "gpt-4o", DefaultContextWindow, false},
		{"unknown deepseek", "deepseek-chat", DefaultContextWindow, false},
		{"unknown custom model", "custom-provider/unknown-model-xyz", DefaultContextWindow, false},
		{"empty model string", "", DefaultContextWindow, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotLimit, gotKnown := LookupContextWindow(tt.model)
			assert.Equal(t, tt.wantLimit, gotLimit, "limit mismatch for model %s", tt.model)
			assert.Equal(t, tt.wantKnown, gotKnown, "known mismatch for model %s", tt.model)

			gotHelper := GetModelContextWindow(tt.model)
			assert.Equal(t, tt.wantLimit, gotHelper, "GetModelContextWindow mismatch for model %s", tt.model)
		})
	}
}
