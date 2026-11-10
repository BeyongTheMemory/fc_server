package vo

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// MaxRegionRunes 省、市名称的最大字符数。
const MaxRegionRunes = 32

// Location 服务端为玩家解析并保存的标准省市(specs/004),决定玩家进入哪个地区榜。
// 只来自逆地址解析,不接受客户端填写;不保存坐标与区县。
// 直辖市的省市同名;City 为空表示只参与省榜。零值表示没有地区。
type Location struct {
	Province string
	City     string
}

func (l Location) IsZero() bool { return l.Province == "" && l.City == "" }

// Validate 可用于地区榜的地区:省份必填;名称不超过 MaxRegionRunes 个字符,
// 不含控制字符与 `|`(排行榜 key 的路径分隔符)。
func (l Location) Validate() error {
	if l.Province == "" {
		return errors.New("province is required")
	}
	for _, name := range []string{l.Province, l.City} {
		if !utf8.ValidString(name) || utf8.RuneCountInString(name) > MaxRegionRunes {
			return errors.New("region name is too long or not valid UTF-8")
		}
		if strings.ContainsAny(name, "|\r\n\t") || strings.TrimSpace(name) != name {
			return errors.New("region name contains illegal characters")
		}
	}
	return nil
}
