package vo

// Location 成绩所属地区:服务端为玩家解析保存的标准省市(specs/004),不接受客户端指定。
// 直辖市的省市同名;City 可为空(只参与省榜);Province 为空表示不参与地区榜。
type Location struct {
	Province string
	City     string
}
