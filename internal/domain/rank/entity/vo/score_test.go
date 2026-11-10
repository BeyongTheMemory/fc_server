package vo

import (
	"strings"
	"testing"
)

func TestParseCultivation(t *testing.T) {
	for _, in := range []string{
		"0", "9", "10", "123456", "9007199254740992", "9007199254740993",
		"9223372036854775808", // > int64
		strings.Repeat("9", DefaultCultivationDigits),
	} {
		got, err := ParseCultivation(in)
		if err != nil || string(got) != in {
			t.Errorf("ParseCultivation(%q) = (%q, %v), want unchanged", in, got, err)
		}
	}
	for _, bad := range []string{
		"", "00", "007", "-1", "+5", "1.5", "1e3", "1e+21", "9.31e+23", "12a", " 12", "12 ", "0x10",
		"１２", // 全角数字
		strings.Repeat("9", DefaultCultivationDigits+1),
	} {
		if got, err := ParseCultivation(bad); err == nil {
			t.Errorf("ParseCultivation(%q) = %q, want error", bad, got)
		}
	}
}

func TestSetMaxCultivationDigits(t *testing.T) {
	defer func() { _ = SetMaxCultivationDigits(DefaultCultivationDigits) }()
	for _, bad := range []int{0, MinCultivationDigitsLimit - 1, MaxCultivationDigitsLimit + 1} {
		if err := SetMaxCultivationDigits(bad); err == nil {
			t.Errorf("SetMaxCultivationDigits(%d) should fail", bad)
		}
	}
	if MaxCultivationDigits() != DefaultCultivationDigits {
		t.Fatal("invalid limit must not change the current value")
	}
	if err := SetMaxCultivationDigits(MinCultivationDigitsLimit); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCultivation(strings.Repeat("9", MinCultivationDigitsLimit)); err != nil {
		t.Errorf("value at limit rejected: %v", err)
	}
	if _, err := ParseCultivation(strings.Repeat("9", MinCultivationDigitsLimit+1)); err == nil {
		t.Error("value above limit accepted")
	}
	if err := SetMaxCultivationDigits(MaxCultivationDigitsLimit); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCultivation("1" + strings.Repeat("0", MaxCultivationDigitsLimit-1)); err != nil {
		t.Errorf("4096-digit value rejected: %v", err)
	}
}

func TestCultivationCompare(t *testing.T) {
	tests := []struct {
		a, b Cultivation
		want int
	}{
		{"9", "10", -1},
		{"100", "99", 1},
		{"12345", "12345", 0},
		{"12346", "12345", 1},
		{"9007199254740993", "9007199254740992", 1},
		{"", "0", 0},
		{Cultivation("1" + strings.Repeat("0", 300)), Cultivation("9" + strings.Repeat("9", 299)), 1},
	}
	for _, tt := range tests {
		if got := tt.a.Compare(tt.b); got != tt.want {
			t.Errorf("%q vs %q = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestScoreCompareOrder(t *testing.T) {
	s := func(stage int64, last, total string) Score {
		return Score{Stage: stage, StageCultivation: Cultivation(last), TotalCultivation: Cultivation(total)}
	}
	if s(10, "0", "0").Compare(s(9, "9"+strings.Repeat("9", 100), "1")) != 1 {
		t.Error("higher stage must win regardless of cultivation size")
	}
	if s(9, "1000", "1").Compare(s(9, "999", strings.Repeat("9", 50))) != 1 {
		t.Error("last-stage cultivation decides before total")
	}
	if s(9, "5", "100").Compare(s(9, "5", "99")) != 1 || s(9, "5", "99").Compare(s(9, "5", "99")) != 0 {
		t.Error("total decides last")
	}
	if !(Score{}).IsZero() || s(1, "0", "0").IsZero() {
		t.Error("IsZero must mean no stage")
	}
}
