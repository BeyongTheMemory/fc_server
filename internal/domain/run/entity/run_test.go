package entity

import (
	"strings"
	"testing"
)

func TestNormalizeDreamSeed(t *testing.T) {
	ok := []struct{ in, want string }{
		{"梦蝶 000123-X", "梦蝶 000123-X"},
		{"  \t\u3000\ufeffAbC 007\u2028\n", "AbC 007"},
		{"0001", "0001"},
		{"a\u0085", "a\u0085"}, // JS trim 不去掉 U+0085
		{strings.Repeat("蝶", 128), strings.Repeat("蝶", 128)},
		{strings.Repeat("😀", 64), strings.Repeat("😀", 64)}, // 每个 2 个 UTF-16 code unit
	}
	for _, c := range ok {
		if got, err := NormalizeDreamSeed(c.in); err != nil || got != c.want {
			t.Errorf("NormalizeDreamSeed(%q) = (%q, %v), want %q", c.in, got, err, c.want)
		}
	}
	bad := []string{"", "   ", "\u3000", "a\x00b", "a\x1fb", "a\x7fb", "a\tb",
		strings.Repeat("蝶", 129), strings.Repeat("😀", 64) + "a", "\xff"}
	for _, in := range bad {
		if got, err := NormalizeDreamSeed(in); err == nil {
			t.Errorf("NormalizeDreamSeed(%q) = %q, want error", in, got)
		}
	}
}
