package utils

import (
	"strings"
	"testing"
)

func TestEstimateTokens(t *testing.T) {
	for _, s := range []string{"", " \t\r\n", "hello world", "xin chào\u00a0Việt Nam", "a\u2003b\u0085c", "你好 世界", "a\xffb c"} {
		if got, want := EstimateTokens(s), len(strings.Fields(s)); got != want {
			t.Fatalf("EstimateTokens(%q) = %d, want %d", s, got, want)
		}
	}
}

func TestCompletionTokenParts(t *testing.T) {
	for _, parts := range [][]string{
		{"", ""}, {"hello", "world"}, {"hello ", "world"},
		{"hello", " world"}, {"xin chào", "\u2003Việt Nam"},
		{"", "reasoning"}, {"reply", ""}, {"a", "", "b c"},
	} {
		if got, want := EstimateCompletionTokens(parts...), len(strings.Fields(strings.Join(parts, ""))); got != want {
			t.Fatalf("parts %q: got %d, want %d", parts, got, want)
		}
	}
}

func BenchmarkEstimateTokens(b *testing.B) {
	s := strings.Repeat("hello world xin chào\n", 4096)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		EstimateTokens(s)
	}
}
