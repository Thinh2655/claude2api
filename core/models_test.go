package core

import "testing"

func TestResolveThinkingEffortSuffix(t *testing.T) {
	cases := []struct {
		in, base, effort, mode, paprika string
	}{
		{"claude-sonnet-5-6", "claude-sonnet-5-6", "medium", "auto", ""},
		{"claude-sonnet-5-6-max-think", "claude-sonnet-5-6", "max", "auto", "extended"},
		{"claude-sonnet-5-6-extra", "claude-sonnet-5-6", "xhigh", "auto", ""},
		{"claude-sonnet-5-think", "claude-sonnet-5", "high", "auto", "extended"},
		// Models not in the table still get their suffix split off.
		{"claude-new-9-max-think", "claude-new-9", "max", "auto", "extended"},
		{"claude-new-9", "claude-new-9", "medium", "auto", ""},
	}
	for _, c := range cases {
		base, effort, mode, paprika := ResolveThinking(c.in)
		if base != c.base || effort != c.effort || mode != c.mode || paprika != c.paprika {
			t.Errorf("ResolveThinking(%q) = %q %q %q %q, want %q %q %q %q",
				c.in, base, effort, mode, paprika, c.base, c.effort, c.mode, c.paprika)
		}
	}
}
