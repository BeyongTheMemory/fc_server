package tencentmap

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fc_server/internal/domain/person/entity/vo"
	"fc_server/internal/domain/person/provider"
)

const testKey = "TEST-KEY-SECRET"

func newTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *http.Request) {
	t.Helper()
	var got http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = *r.Clone(context.Background())
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(testKey, "", time.Second)
	c.baseURL = srv.URL
	return c, &got
}

func reply(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

var hangzhou = provider.Coordinate{Latitude: 30.274085, Longitude: 120.15507, Type: provider.CoordinateGCJ02}

func TestResolveNormalizesChineseRegions(t *testing.T) {
	tests := []struct {
		name string
		body string
		want vo.Location
	}{
		{"province and city",
			`{"status":0,"message":"query ok","result":{"address_component":{"nation":"中国","province":"浙江省","city":"杭州市","district":"西湖区"},"ad_info":{"nation_code":"156","adcode":"330106"}}}`,
			vo.Location{Province: "浙江省", City: "杭州市"}},
		{"municipality",
			`{"status":0,"result":{"address_component":{"nation":"中国","province":"北京市","city":"北京市","district":"海淀区"},"ad_info":{"nation_code":"156"}}}`,
			vo.Location{Province: "北京市", City: "北京市"}},
		{"province only",
			`{"status":0,"result":{"address_component":{"nation":"中国","province":"湖北省","city":"","district":"仙桃市"},"ad_info":{"nation_code":"156"}}}`,
			vo.Location{Province: "湖北省"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, req := newTestClient(t, reply(tt.body))
			got, err := c.Resolve(context.Background(), hangzhou)
			if err != nil || got != tt.want {
				t.Fatalf("Resolve = (%+v, %v), want %+v", got, err, tt.want)
			}
			q := req.URL.Query()
			if req.URL.Path != geocoderPath || q.Get("key") != testKey || q.Get("location") != "30.274085,120.155070" || q.Get("get_poi") != "0" {
				t.Errorf("request = %s", req.URL.String())
			}
			if q.Has("sig") {
				t.Error("sig must be omitted without SK")
			}
		})
	}
}

func TestResolveErrorClassification(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    error
	}{
		{"overseas", reply(`{"status":0,"result":{"address_component":{"nation":"美国","province":"California","city":"San Francisco"},"ad_info":{"nation_code":"840"}}}`), provider.ErrLocationUnresolvable},
		{"no province", reply(`{"status":0,"result":{"address_component":{"nation":"中国","province":""},"ad_info":{"nation_code":"156"}}}`), provider.ErrLocationUnresolvable},
		{"no result", reply(`{"status":347,"message":"查询无结果"}`), provider.ErrLocationUnresolvable},
		{"daily quota", reply(`{"status":121,"message":"此key每日调用量已达到上限"}`), provider.ErrLocationBusy},
		{"qps quota", reply(`{"status":120,"message":"此key每秒请求量已达到上限"}`), provider.ErrLocationBusy},
		{"bad signature", reply(`{"status":111,"message":"签名验证失败"}`), provider.ErrUpstream},
		{"bad key", reply(`{"status":311,"message":"key格式错误"}`), provider.ErrUpstream},
		{"pipe in name", reply(`{"status":0,"result":{"address_component":{"province":"浙|江"},"ad_info":{"nation_code":"156"}}}`), provider.ErrUpstream},
		{"bad json", reply(`not json`), provider.ErrUpstream},
		{"http 500", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, provider.ErrUpstream},
		{"timeout", func(w http.ResponseWriter, _ *http.Request) { time.Sleep(300 * time.Millisecond) }, provider.ErrUpstreamTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newTestClient(t, tt.handler)
			c.http.Timeout = 100 * time.Millisecond
			_, err := c.Resolve(context.Background(), hangzhou)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			// 错误文本不得包含密钥、坐标、URL 或供应商原文
			for _, leak := range []string{testKey, "30.27", "120.15", "http://", "127.0.0.1", "California", "上限", "格式", "签名"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error %q leaks %q", err.Error(), leak)
				}
			}
		})
	}
	c, _ := newTestClient(t, reply(`{}`))
	if _, err := c.Resolve(context.Background(), provider.Coordinate{Type: "bd09"}); !errors.Is(err, provider.ErrLocationUnresolvable) {
		t.Errorf("unsupported coordinate type err = %v", err)
	}
}

func TestResolveSignsWithSK(t *testing.T) {
	c, req := newTestClient(t, reply(`{"status":0,"result":{"address_component":{"province":"浙江省","city":"杭州市"},"ad_info":{"nation_code":"156"}}}`))
	c.sk = "SK-SECRET"
	if _, err := c.Resolve(context.Background(), hangzhou); err != nil {
		t.Fatal(err)
	}
	q := req.URL.Query()
	want := sign(geocoderPath, map[string]string{"key": testKey, "location": "30.274085,120.155070", "get_poi": "0"}, "SK-SECRET")
	if q.Get("sig") != want || len(want) != 32 {
		t.Errorf("sig = %q, want %q", q.Get("sig"), want)
	}
	if strings.Contains(req.URL.RawQuery, "SK-SECRET") {
		t.Error("SK must never be sent")
	}
}

func TestSignFormat(t *testing.T) {
	// md5("/ws/geocoder/v1/?a=1&b=2" + "sk")
	if got := sign("/ws/geocoder/v1/", map[string]string{"b": "2", "a": "1"}, "sk"); got != "c8f60b2089cb0341911bd5da3eb0bc6a" {
		t.Errorf("sign = %q", got)
	}
	a := sign("/p", map[string]string{"b": "2", "a": "1"}, "sk")
	b := sign("/p", map[string]string{"a": "1", "b": "2"}, "sk")
	if a != b {
		t.Error("signature must not depend on map order")
	}
}

func TestResolveConvertsWGS84(t *testing.T) {
	c, req := newTestClient(t, reply(`{"status":0,"result":{"address_component":{"province":"北京市","city":"北京市"},"ad_info":{"nation_code":"156"}}}`))
	// 天安门 WGS-84 → GCJ-02 偏移约 0.0013°/0.0062°
	if _, err := c.Resolve(context.Background(), provider.Coordinate{Latitude: 39.9087, Longitude: 116.3975, Type: provider.CoordinateWGS84}); err != nil {
		t.Fatal(err)
	}
	if loc := req.URL.Query().Get("location"); loc == "39.908700,116.397500" || !strings.HasPrefix(loc, "39.91") {
		t.Errorf("wgs84 location sent unchanged or wrong: %s", loc)
	}
}

func TestWGS84ToGCJ02(t *testing.T) {
	lat, lng := wgs84ToGCJ02(39.9087, 116.3975)
	if math.Abs(lat-39.9101) > 0.001 || math.Abs(lng-116.4037) > 0.001 {
		t.Errorf("beijing = %f,%f", lat, lng)
	}
	if lat, lng := wgs84ToGCJ02(37.7749, -122.4194); lat != 37.7749 || lng != -122.4194 {
		t.Error("coordinates outside China must not shift")
	}
}
