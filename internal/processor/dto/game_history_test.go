package dto

import (
	"strings"
	"testing"

	"fc_server/internal/domain/rank/entity/vo"
	"fc_server/internal/domain/record/entity"
)

const validHistoryBody = `{"client_run_id":"m5v8v8q0-1","finished_at_ms":1793380000000,"mode":"ranked","outcome":"stopped","stage":12,"stage_name":"大乘 - 圆满","total_cultivation":"864000"}`

func TestParseGameHistoryUpload(t *testing.T) {
	s, err := ParseGameHistoryUpload([]byte(validHistoryBody))
	if err != nil {
		t.Fatalf("valid body rejected: %v", err)
	}
	want := entity.GameHistorySummary{
		ClientRunID: "m5v8v8q0-1", FinishedAtMs: 1_793_380_000_000, Mode: "ranked",
		Outcome: "stopped", Stage: 12, StageName: "大乘 - 圆满", TotalCultivation: "864000",
	}
	if s != want {
		t.Errorf("summary = %+v, want %+v", s, want)
	}
	// 零修为的规范形式 "0" 合法
	if _, err := ParseGameHistoryUpload([]byte(strings.Replace(validHistoryBody, `"864000"`, `"0"`, 1))); err != nil {
		t.Errorf("zero cultivation rejected: %v", err)
	}
}

func TestParseGameHistoryUploadRejects(t *testing.T) {
	replace := func(old, new string) string { return strings.Replace(validHistoryBody, old, new, 1) }
	for name, body := range map[string]string{
		"null run id":          replace(`"m5v8v8q0-1"`, `null`),
		"empty run id":         replace(`"m5v8v8q0-1"`, `""`),
		"run id underscore":    replace(`"m5v8v8q0-1"`, `"run_1"`),
		"run id non-ascii":     replace(`"m5v8v8q0-1"`, `"对局一"`),
		"run id too long":      replace(`"m5v8v8q0-1"`, `"`+strings.Repeat("a", 97)+`"`),
		"missing finished_at":  replace(`"finished_at_ms":1793380000000,`, ``),
		"zero finished_at":     replace(`1793380000000`, `0`),
		"negative finished_at": replace(`1793380000000`, `-1`),
		"float finished_at":    replace(`1793380000000`, `1793380000000.5`),
		"string finished_at":   replace(`1793380000000`, `"1793380000000"`),
		"bad mode":             replace(`"ranked"`, `"pvp"`),
		"bad outcome":          replace(`"stopped"`, `"escaped"`),
		"zero stage":           replace(`"stage":12`, `"stage":0`),
		"unsafe stage":         replace(`"stage":12`, `"stage":9007199254740992`),
		"float stage":          replace(`"stage":12`, `"stage":1.5`),
		"empty stage_name":     replace(`"大乘 - 圆满"`, `""`),
		"stage_name too long":  replace(`"大乘 - 圆满"`, `"`+strings.Repeat("长", 129)+`"`),
		"cultivation number":   replace(`"864000"`, `864000`),
		"cultivation sign":     replace(`"864000"`, `"+864000"`),
		"cultivation leading0": replace(`"864000"`, `"0864000"`),
		"cultivation decimal":  replace(`"864000"`, `"8640.5"`),
		"cultivation sci":      replace(`"864000"`, `"8.64e+5"`),
		"cultivation too long": replace(`"864000"`, `"1`+strings.Repeat("0", vo.DefaultCultivationDigits)+`"`),
		"cultivation empty":    replace(`"864000"`, `""`),
		"unknown field":        replace(`"stage":12`, `"seed":"abc","stage":12`),
		"trailing garbage":     validHistoryBody + `{"x":1}`,
		"not an object":        `["client_run_id"]`,
		"empty body":           ``,
		"invalid utf8":         replace(`"大乘 - 圆满"`, "\"\xff\xfe\""),
	} {
		if _, err := ParseGameHistoryUpload([]byte(body)); err == nil {
			t.Errorf("%s: accepted, want error (body: %s)", name, body)
		}
	}
	// 128 个字符的 stage_name(按字符计数,不是字节)合法
	ok := strings.Replace(validHistoryBody, `"大乘 - 圆满"`, `"`+strings.Repeat("长", 128)+`"`, 1)
	if _, err := ParseGameHistoryUpload([]byte(ok)); err != nil {
		t.Errorf("128-char stage_name rejected: %v", err)
	}
	// 默认上限位数的修为合法
	ok = strings.Replace(validHistoryBody, `"864000"`, `"1`+strings.Repeat("0", vo.DefaultCultivationDigits-1)+`"`, 1)
	if _, err := ParseGameHistoryUpload([]byte(ok)); err != nil {
		t.Errorf("max-digit cultivation rejected: %v", err)
	}
}

func TestHistoryCursorRoundTrip(t *testing.T) {
	c := entity.HistoryCursor{CreatedAtMs: 1_793_380_000_000, RecordID: strings.Repeat("9f1c", 8)}
	limit, decoded, err := ParseHistoryQuery("", EncodeHistoryCursor(c))
	if err != nil || limit != 20 || decoded == nil || *decoded != c {
		t.Fatalf("round trip = (limit %d, %+v, %v)", limit, decoded, err)
	}
}

func TestParseHistoryQuery(t *testing.T) {
	if limit, cursor, err := ParseHistoryQuery("", ""); err != nil || limit != 20 || cursor != nil {
		t.Errorf("defaults = (%d, %v, %v)", limit, cursor, err)
	}
	for _, s := range []string{"1", "50"} {
		if _, _, err := ParseHistoryQuery(s, ""); err != nil {
			t.Errorf("limit %s rejected: %v", s, err)
		}
	}
	for _, s := range []string{"0", "51", "-1", "abc", "2.5"} {
		if _, _, err := ParseHistoryQuery(s, ""); err == nil {
			t.Errorf("limit %s accepted, want error", s)
		}
	}
	valid := EncodeHistoryCursor(entity.HistoryCursor{CreatedAtMs: 1, RecordID: strings.Repeat("a", 32)})
	for name, s := range map[string]string{
		"not base64":     "!!",
		"no separator":   "MTIzNA",          // "1234"
		"bad record id":  "MTI6eHl6",        // "12:xyz"
		"zero timestamp": "MDo" + valid[2:], // 拼不出合法形态也必须拒绝
		"plain text":     "hello world",
	} {
		if _, _, err := ParseHistoryQuery("", s); err == nil {
			t.Errorf("cursor %s (%s) accepted, want error", name, s)
		}
	}
}
