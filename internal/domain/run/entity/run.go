package entity

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// 对局票的成绩归属:普通局进天榜/地榜/人榜,梦蝶局只进冥榜。
// 归属在签发时写进票据且不可变,上报成绩时不由客户端选择。
const (
	ModeRanked = "ranked" // 普通局(POST /runs/start),种子由服务端生成
	ModeDream  = "dream"  // 梦蝶局(POST /runs/dream/start),种子由玩家输入
)

// MaxDreamSeedUnits 梦蝶种子最多 128 个 UTF-16 code unit(与前端 String.length 一致)。
const MaxDreamSeedUnits = 128

// Run 一张对局票:玩家开一局可上榜的对局时由服务端签发,结束上报成绩时凭票提交,每局只能提交一次成绩。
type Run struct {
	ID          string // 32 位十六进制随机串
	UserID      string
	Mode        string // ModeRanked / ModeDream;旧票据没有 mode,按普通局处理
	Seed        string // 本局随机种子
	StartedAtMs int64
	ExpiresAtMs int64
	// SubmittedFingerprint 已占用提交名额的成绩指纹,空表示尚未提交。
	SubmittedFingerprint string
}

// IsDream 是否为梦蝶局票据(成绩只进冥榜)。
func (r *Run) IsDream() bool { return r.Mode == ModeDream }

// NormalizeMode 存储中缺失或未知的 mode 一律视为普通局。
func NormalizeMode(mode string) string {
	if mode == ModeDream {
		return ModeDream
	}
	return ModeRanked
}

// NormalizeDreamSeed 按前端规则规范化梦蝶种子:去掉首尾空白(与 JavaScript String.prototype.trim
// 相同的字符集),非空,最多 MaxDreamSeedUnits 个 UTF-16 code unit,不含 U+0000–U+001F、U+007F。
// 保留大小写、前导零、中文与内部空格,不数值化、不截断。
func NormalizeDreamSeed(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("seed must be valid UTF-8")
	}
	seed := strings.TrimFunc(raw, isJSTrimSpace)
	if seed == "" {
		return "", errors.New("seed is required")
	}
	units := 0
	for _, r := range seed {
		if r <= 0x1F || r == 0x7F {
			return "", errors.New("seed must not contain control characters")
		}
		units += utf16.RuneLen(r)
	}
	if units > MaxDreamSeedUnits {
		return "", errors.New("seed must be at most 128 UTF-16 code units")
	}
	return seed, nil
}

// isJSTrimSpace JavaScript trim 去除的字符:WhiteSpace(TAB/VT/FF/ZWNBSP 与 Zs 类)和 LineTerminator(LF/CR/LS/PS)。
// 注意与 unicode.IsSpace 不同:不含 U+0085,含 U+FEFF。
func isJSTrimSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', 0xFEFF, 0x2028, 0x2029:
		return true
	}
	return unicode.Is(unicode.Zs, r)
}
