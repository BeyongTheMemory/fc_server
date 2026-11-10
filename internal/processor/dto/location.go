package dto

import (
	"errors"
	"math"

	"fc_server/internal/domain/person/entity"
	"fc_server/internal/domain/person/provider"
)

// ResolveLocationRequest POST /location/resolve,需要 `Authorization: Bearer <token>`。
//
//	{"latitude":30.2,"longitude":120.1,"coordinate_type":"gcj02"}
//
// 服务端用腾讯位置服务逆地址解析出标准省市并保存到当前玩家,之后 /upload_score 与 /fetch_rank
// 都使用这份地区(客户端无法指定地区)。坐标只用于本次解析,不落库、不写日志、不回显。
//
// 客户端要求:
//   - 玩家主动开启“地区榜”位置用途授权(scope.userFuzzyLocation)后,调用
//     wx.getFuzzyLocation({type:'gcj02'}) 取模糊坐标再调用本接口;已授权时可在进入排行榜前自动调用,
//     拒绝授权时不调用,地榜显示空态与“开启地区榜”入口。不要用 wx.getLocation 精确定位代替。
//   - latitude ∈ [-90,90]、longitude ∈ [-180,180],JSON 数字;coordinate_type 必填,"gcj02" 或 "wgs84"。
//   - 同一玩家每分钟最多 5 次(LOCATION_RESOLVE_LIMIT/WINDOW),超出 429。解析一次即可多端共享,
//     不需要每次启动都调用;建议地区为空或 resolved_at 超过约 1 天时再刷新。
//   - 422:海外、海域或无法确定省份,地区保持原样;502/504:地图服务失败或超时,可稍后重试,地区保持原样;
//     503:服务端未配置地图服务。以上情况天榜、人榜照常可用。
type ResolveLocationRequest struct {
	Latitude       *float64 `json:"latitude"`
	Longitude      *float64 `json:"longitude"`
	CoordinateType string   `json:"coordinate_type"`
}

func (r *ResolveLocationRequest) Validate() error {
	if r == nil {
		return errors.New("request body is required")
	}
	if r.Latitude == nil || r.Longitude == nil {
		return errors.New("latitude and longitude are required")
	}
	lat, lng := *r.Latitude, *r.Longitude
	if math.IsNaN(lat) || math.IsNaN(lng) || lat < -90 || lat > 90 || lng < -180 || lng > 180 {
		return errors.New("latitude must be within [-90,90] and longitude within [-180,180]")
	}
	switch provider.CoordinateType(r.CoordinateType) {
	case provider.CoordinateGCJ02, provider.CoordinateWGS84:
		return nil
	default:
		return errors.New(`coordinate_type must be "gcj02" or "wgs84"`)
	}
}

func (r *ResolveLocationRequest) ToCoordinate() provider.Coordinate {
	return provider.Coordinate{Latitude: *r.Latitude, Longitude: *r.Longitude, Type: provider.CoordinateType(r.CoordinateType)}
}

// LocationDto 服务端保存的标准省市。直辖市的 province 与 city 同名;city 可能为空(只参与省榜)。
type LocationDto struct {
	Province string `json:"province"`
	City     string `json:"city"`
}

// LocationResponse POST /location/resolve、GET /users/me/location 的响应。
// 没有地区时 {"location":null,"resolved_at":null}。resolved_at 为解析时间(Unix 秒)。
type LocationResponse struct {
	Location   *LocationDto `json:"location"`
	ResolvedAt *int64       `json:"resolved_at"`
}

func NewLocationResponse(p *entity.Person) *LocationResponse {
	if p == nil || p.Location.Province == "" {
		return &LocationResponse{}
	}
	at := p.LocationResolvedAt
	return &LocationResponse{
		Location:   &LocationDto{Province: p.Location.Province, City: p.Location.City},
		ResolvedAt: &at,
	}
}
