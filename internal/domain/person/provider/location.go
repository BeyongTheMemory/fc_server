package provider

import (
	"context"
	"errors"

	"fc_server/internal/domain/person/entity/vo"
)

// ErrLocationUnresolvable 坐标无法解析为受支持的省份(海外、海域、缺少省级行政区等)→ 422。
// 地图服务失败与超时复用 ErrUpstream(502)与 ErrUpstreamTimeout(504)。
var ErrLocationUnresolvable = errors.New("location cannot be resolved to a supported province")

// ErrLocationBusy 地图服务额度不足:超过全局每秒/每日调用预算,或供应商返回超并发/超日配额 → 503,
// 客户端稍后重试即可,已保存的地区不变。
var ErrLocationBusy = errors.New("location service is busy")

// CoordinateType 客户端坐标系。wx.getFuzzyLocation 推荐 gcj02(国测局坐标)。
type CoordinateType string

const (
	CoordinateGCJ02 CoordinateType = "gcj02"
	CoordinateWGS84 CoordinateType = "wgs84"
)

// Coordinate 玩家授权后一次性提交的模糊坐标。只作为本次逆地址解析的输入,
// 不得持久化、缓存、写日志或出现在错误信息中。
type Coordinate struct {
	Latitude  float64
	Longitude float64
	Type      CoordinateType
}

// LocationResolver 逆地址解析:坐标 → 标准省市。供应商地址与密钥由实现方从服务端配置读取。
// 返回的错误只能是 ErrLocationUnresolvable、ErrLocationBusy、ErrUpstream、ErrUpstreamTimeout 之一(可包装),
// 且不得包含坐标、请求 URL、密钥或供应商原始响应。
type LocationResolver interface {
	Resolve(ctx context.Context, coord Coordinate) (vo.Location, error)
}
