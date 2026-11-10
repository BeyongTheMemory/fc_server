// Package tencentmap 用腾讯位置服务 WebService 逆地址解析把玩家模糊坐标解析为标准省市(specs/004)。
// 请求 URL 携带密钥与坐标,因此本包返回的错误从不包含原始 *url.Error、URL、坐标或供应商响应原文。
package tencentmap

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"fc_server/internal/domain/person/entity/vo"
	"fc_server/internal/domain/person/provider"
)

const (
	defaultBaseURL   = "https://apis.map.qq.com"
	geocoderPath     = "/ws/geocoder/v1/"
	maxResponseBytes = 256 << 10
	chinaNationCode  = "156"
)

// 腾讯位置服务状态码:0 成功;120/121 超出每秒/每日配额(繁忙,稍后重试);347 查询无结果
// (海域、无行政区划等)。其余视为上游失败(110/112 来源或 IP 未授权、111 签名错误、311 key 格式错误等)。
const (
	statusOK            = 0
	statusQPSExceeded   = 120 // 此key每秒请求量已达到上限
	statusDailyExceeded = 121 // 此key每日调用量已达到上限
	statusNoResult      = 347
)

type Client struct {
	key     string
	sk      string // 可选的签名密钥(SK);为空时不签名
	baseURL string
	http    *http.Client
}

var _ provider.LocationResolver = (*Client)(nil)

// NewClient key 为 WebService API Key;sk 非空时按腾讯位置服务签名规则附加 sig。
func NewClient(key, sk string, timeout time.Duration) *Client {
	return &Client{
		key:     key,
		sk:      sk,
		baseURL: defaultBaseURL,
		http: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Error 分类后的解析错误;Error() 只含分类、状态码与固定说明,可以安全写日志。
type Error struct {
	Kind   error
	Status int
	Detail string
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("reverse geocode: %v", e.Kind)
	if e.Status != 0 {
		msg += fmt.Sprintf(" (status=%d)", e.Status)
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Kind }

type geocoderResponse struct {
	Status int `json:"status"`
	Result struct {
		AddressComponent struct {
			Nation   string `json:"nation"`
			Province string `json:"province"`
			City     string `json:"city"`
		} `json:"address_component"`
		AdInfo struct {
			NationCode string `json:"nation_code"`
		} `json:"ad_info"`
	} `json:"result"`
}

func (c *Client) Resolve(ctx context.Context, coord provider.Coordinate) (vo.Location, error) {
	lat, lng := coord.Latitude, coord.Longitude
	switch coord.Type {
	case provider.CoordinateGCJ02:
	case provider.CoordinateWGS84:
		lat, lng = wgs84ToGCJ02(lat, lng)
	default:
		return vo.Location{}, &Error{Kind: provider.ErrLocationUnresolvable, Detail: "unsupported coordinate type"}
	}

	params := map[string]string{
		"key":      c.key,
		"location": strconv.FormatFloat(lat, 'f', 6, 64) + "," + strconv.FormatFloat(lng, 'f', 6, 64),
		"get_poi":  "0",
	}
	if c.sk != "" {
		params["sig"] = sign(geocoderPath, params, c.sk)
	}
	query := url.Values{}
	for k, v := range params {
		query.Set(k, v)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+geocoderPath+"?"+query.Encode(), nil)
	if err != nil {
		return vo.Location{}, &Error{Kind: provider.ErrUpstream, Detail: "build request"}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return vo.Location{}, transportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return vo.Location{}, &Error{Kind: provider.ErrUpstream, Detail: fmt.Sprintf("http status %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return vo.Location{}, transportError(err)
	}
	if len(body) > maxResponseBytes {
		return vo.Location{}, &Error{Kind: provider.ErrUpstream, Detail: "response too large"}
	}
	var r geocoderResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return vo.Location{}, &Error{Kind: provider.ErrUpstream, Detail: "invalid json response"}
	}
	switch r.Status {
	case statusOK:
	case statusNoResult:
		return vo.Location{}, &Error{Kind: provider.ErrLocationUnresolvable, Status: r.Status}
	case statusQPSExceeded, statusDailyExceeded:
		return vo.Location{}, &Error{Kind: provider.ErrLocationBusy, Status: r.Status}
	default:
		return vo.Location{}, &Error{Kind: provider.ErrUpstream, Status: r.Status}
	}
	return normalize(r)
}

// normalize 只接受中国(nation_code 156)且有省级行政区的结果。直辖市的省市同名;
// 省直辖县级行政单位等没有地级市的位置只保留省份。
func normalize(r geocoderResponse) (vo.Location, error) {
	ac := r.Result.AddressComponent
	if r.Result.AdInfo.NationCode != chinaNationCode {
		return vo.Location{}, &Error{Kind: provider.ErrLocationUnresolvable, Detail: "outside supported area"}
	}
	loc := vo.Location{Province: strings.TrimSpace(ac.Province), City: strings.TrimSpace(ac.City)}
	if loc.Province == "" {
		return vo.Location{}, &Error{Kind: provider.ErrLocationUnresolvable, Detail: "no province"}
	}
	if err := loc.Validate(); err != nil {
		return vo.Location{}, &Error{Kind: provider.ErrUpstream, Detail: "invalid region name"}
	}
	return loc, nil
}

// sign 腾讯位置服务签名:md5(path + "?" + 按 key 升序拼接的未编码参数 + SK)。
func sign(path string, params map[string]string, sk string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + params[k]
	}
	sum := md5.Sum([]byte(path + "?" + strings.Join(parts, "&") + sk))
	return hex.EncodeToString(sum[:])
}

// transportError 把网络错误归类为超时或上游失败,丢弃可能携带 URL(含密钥与坐标)的原始错误文本。
func transportError(err error) error {
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return &Error{Kind: provider.ErrUpstreamTimeout}
	case errors.Is(err, context.Canceled):
		return &Error{Kind: provider.ErrUpstreamTimeout, Detail: "request canceled"}
	default:
		return &Error{Kind: provider.ErrUpstream, Detail: "transport error"}
	}
}
