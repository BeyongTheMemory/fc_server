package vo

// AddressLevel 榜单范围层级。地区只到省、市两级(specs/004:区县不参与榜单)。
type AddressLevel uint16

const (
	Nation AddressLevel = iota // 全国(天榜)
	Province
	City
)

// GetLocationValue 根据地址级别获取对应的地区名;全国为空。
func (level AddressLevel) GetLocationValue(location *Location) string {
	switch level {
	case Province:
		return location.Province
	case City:
		return location.City
	default:
		return ""
	}
}
