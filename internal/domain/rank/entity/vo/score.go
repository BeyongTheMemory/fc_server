package vo

import (
	"fmt"
	"strconv"
)

// 修为位数上限(specs/004):默认 1024,可由 MAX_CULTIVATION_DIGITS 在 [MinCultivationDigitsLimit,
// MaxCultivationDigitsLimit] 内配置。上限受排行榜成员编码中 4 位长度前缀约束(≤9999)。
const (
	DefaultCultivationDigits  = 1024
	MinCultivationDigitsLimit = 16
	MaxCultivationDigitsLimit = 4096
)

var maxCultivationDigits = DefaultCultivationDigits

// SetMaxCultivationDigits 启动时注入位数上限;越界时保持原值并返回错误。
func SetMaxCultivationDigits(n int) error {
	if n < MinCultivationDigitsLimit || n > MaxCultivationDigitsLimit {
		return fmt.Errorf("max cultivation digits must be between %d and %d", MinCultivationDigitsLimit, MaxCultivationDigitsLimit)
	}
	maxCultivationDigits = n
	return nil
}

// MaxCultivationDigits 当前生效的修为位数上限。
func MaxCultivationDigits() int { return maxCultivationDigits }

// Cultivation 非负整数修为,以规范十进制字符串保存:`0` 或 `[1-9][0-9]*`。
// 不使用 int64/float64:大罗无尽模式的修为会超过 int64 与 JavaScript 安全整数范围。
type Cultivation string

// ParseCultivation 只接受规范十进制:无符号、空白、前导零、小数点、指数或非 ASCII 数字,
// 位数不超过 MaxCultivationDigits()。
func ParseCultivation(s string) (Cultivation, error) {
	if s == "" {
		return "", fmt.Errorf("is empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return "", fmt.Errorf("must be a non-negative decimal integer string")
		}
	}
	if len(s) > 1 && s[0] == '0' {
		return "", fmt.Errorf("must not have leading zeros")
	}
	if len(s) > maxCultivationDigits {
		return "", fmt.Errorf("exceeds %d digits", maxCultivationDigits)
	}
	return Cultivation(s), nil
}

// CultivationFromInt 由非负 int64 构造(内部与测试使用)。
func CultivationFromInt(n int64) Cultivation {
	if n < 0 {
		n = 0
	}
	return Cultivation(strconv.FormatInt(n, 10))
}

// Compare 数值比较:位数多者大,位数相同按字典序。空值视为 0。
func (c Cultivation) Compare(o Cultivation) int {
	a, b := c.norm(), o.norm()
	switch {
	case len(a) != len(b):
		return cmpInt(len(a), len(b))
	case a == b:
		return 0
	case a > b:
		return 1
	default:
		return -1
	}
}

func (c Cultivation) String() string { return string(c.norm()) }

func (c Cultivation) norm() Cultivation {
	if c == "" {
		return "0"
	}
	return c
}

// Score 一局成绩。排名依次比较:到达的关卡数 → 最后一关修为 → 整局修为总数,
// 三者都相同时由达成时间决定(先达成者在前)。
type Score struct {
	Seed             string      // 服务端签发的上榜对局种子，不参与排名或重试指纹。
	Stage            int64       // 到达的关卡数
	StageCultivation Cultivation // 最后一关获得的修为
	TotalCultivation Cultivation // 整局获得的修为总数
}

// Compare 返回 1 / 0 / -1 表示 s 优于 / 等于 / 劣于 o。
func (s Score) Compare(o Score) int {
	if s.Stage != o.Stage {
		if s.Stage > o.Stage {
			return 1
		}
		return -1
	}
	if c := s.StageCultivation.Compare(o.StageCultivation); c != 0 {
		return c
	}
	return s.TotalCultivation.Compare(o.TotalCultivation)
}

// Fingerprint 唯一标识这份成绩(用于判断同一局的重复提交是否是同一成绩)。
func (s Score) Fingerprint() string {
	return fmt.Sprintf("%d/%s/%s", s.Stage, s.StageCultivation.String(), s.TotalCultivation.String())
}

// IsZero 没有成绩(未上榜)。有效成绩的关卡数至少为 1。
func (s Score) IsZero() bool {
	return s.Stage == 0
}

func cmpInt(a, b int) int {
	switch {
	case a > b:
		return 1
	case a < b:
		return -1
	default:
		return 0
	}
}
