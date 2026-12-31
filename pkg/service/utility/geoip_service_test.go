package utility

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGeoUpstream 模拟一个返回 bilibili 格式响应的数据源
type fakeGeoUpstream struct {
	server *httptest.Server
	hits   atomic.Int32
	fail   atomic.Bool
	body   string
}

func newFakeGeoUpstream(t *testing.T, body string) *fakeGeoUpstream {
	t.Helper()
	u := &fakeGeoUpstream{body: body}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.hits.Add(1)
		if u.fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, u.body)
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *fakeGeoUpstream) provider(name string, hasCoords bool) geoProvider {
	return geoProvider{
		name:      name,
		hasCoords: hasCoords,
		buildURL:  func(ip string) string { return u.server.URL + "/?ip=" + ip },
		parse:     parseBilibiliGeo,
	}
}

const (
	bodyShenzhen = `{"code":0,"data":{"addr":"x","country":"中国","province":"广东","city":"深圳","isp":"电信","latitude":"22.55516","longitude":"114.053879"}}`
	bodyNoCoords = `{"code":0,"data":{"addr":"x","country":"中国","province":"广东","city":"深圳","isp":"电信","latitude":"","longitude":""}}`
)

// 以下两个是 https://api.internetdata.io/<ip> 免 Key 请求的真实响应（保留了全部字段）
const (
	bodyInternetDataGoogle = `{"ip":"8.8.8.8","is_bogon":false,"is_tor":false,"is_relay":false,"is_anycast":true,"location":{"continent":"NA","continent_name":"North America","country":"US","country_name":"United States","timezone":"America/Los_Angeles","currency_code":"USD","currency_name":"Dollar","currency_symbol":"$","flag_emoji":"🇺🇸","flag_unicode":"U+1F1FA U+1F1F8"},"tor":{},"relay":{},"asn":{"asn":15169,"name":"Google LLC","domain":"google.com","prefix":"8.8.8.0/24","country":"US","rpki_status":"valid"},"hostname":"dns.google"}`
	bodyInternetDataBogon  = `{"ip":"192.168.1.1","is_bogon":true,"is_tor":false,"is_relay":false,"is_anycast":false,"location":{"continent":"","continent_name":"","country":"","country_name":"","timezone":"","currency_code":"","currency_name":"","currency_symbol":"","flag_emoji":"","flag_unicode":""},"tor":{},"relay":{},"asn":{"asn":0,"name":"","domain":"","prefix":"","country":"","rpki_status":""},"hostname":""}`
	bodyCountryOnly        = `{"code":0,"data":{"addr":"x","country":"中国","province":"","city":"","latitude":"","longitude":""}}`
)

func newTestGeoService(t *testing.T, providers ...geoProvider) *smartGeoIPService {
	t.Helper()
	cache := NewMemoryCacheService()
	t.Cleanup(cache.(*memoryCacheService).Stop)
	return newGeoIPServiceWithProviders(cache, &http.Client{Timeout: geoProviderTimeout}, providers)
}

func TestGeoIPRotatesAcrossProviders(t *testing.T) {
	a := newFakeGeoUpstream(t, bodyShenzhen)
	b := newFakeGeoUpstream(t, bodyShenzhen)
	svc := newTestGeoService(t, a.provider("a", true), b.provider("b", true))

	for i := 0; i < 4; i++ {
		loc, err := svc.Lookup(fmt.Sprintf("202.96.134.%d", i+1))
		if err != nil || loc != "广东 深圳" {
			t.Fatalf("lookup %d = %q, %v", i, loc, err)
		}
	}
	if a.hits.Load() != 2 || b.hits.Load() != 2 {
		t.Fatalf("requests not rotated evenly: a=%d b=%d", a.hits.Load(), b.hits.Load())
	}
}

func TestGeoIPFailoverAndCooldown(t *testing.T) {
	bad := newFakeGeoUpstream(t, bodyShenzhen)
	bad.fail.Store(true)
	good := newFakeGeoUpstream(t, bodyShenzhen)
	svc := newTestGeoService(t, bad.provider("bad", true), good.provider("good", true))

	for i := 0; i < 3; i++ {
		if _, err := svc.LookupFull(fmt.Sprintf("61.139.2.%d", i+1)); err != nil {
			t.Fatalf("lookup %d failed: %v", i, err)
		}
	}
	if bad.hits.Load() != 1 {
		t.Fatalf("failed provider should be skipped while cooling down, hits=%d", bad.hits.Load())
	}
	if good.hits.Load() != 3 {
		t.Fatalf("healthy provider hits=%d, want 3", good.hits.Load())
	}
}

func TestGeoIPAllProvidersCoolingStillTried(t *testing.T) {
	up := newFakeGeoUpstream(t, bodyShenzhen)
	svc := newTestGeoService(t, up.provider("only", true))
	svc.providers[0].cooldownUntil.Store(time.Now().Add(time.Hour).UnixNano())

	if _, err := svc.LookupFull("61.139.2.69"); err != nil {
		t.Fatalf("cooling provider should still be tried as last resort: %v", err)
	}
}

func TestGeoIPLANShortCircuit(t *testing.T) {
	up := newFakeGeoUpstream(t, bodyShenzhen)
	svc := newTestGeoService(t, up.provider("a", true))

	for _, ip := range []string{"192.168.1.1", "10.0.0.8", "127.0.0.1", "::1", "fe80::1"} {
		loc, err := svc.Lookup(ip)
		if err != nil || loc != geoLANLabel {
			t.Fatalf("Lookup(%s) = %q, %v", ip, loc, err)
		}
		full, err := svc.LookupFull(ip)
		if err != nil || full.Country != geoLANLabel || full.Province != geoLANLabel {
			t.Fatalf("LookupFull(%s) = %+v, %v", ip, full, err)
		}
	}
	if up.hits.Load() != 0 {
		t.Fatalf("LAN IPs must not hit upstream, hits=%d", up.hits.Load())
	}
}

func TestGeoIPInvalidIP(t *testing.T) {
	svc := newTestGeoService(t)
	if loc, err := svc.Lookup("not-an-ip"); err == nil || loc != "未知" {
		t.Fatalf("Lookup(invalid) = %q, %v", loc, err)
	}
}

func TestGeoIPCachesResult(t *testing.T) {
	up := newFakeGeoUpstream(t, bodyShenzhen)
	svc := newTestGeoService(t, up.provider("a", true))

	for i := 0; i < 3; i++ {
		if _, err := svc.LookupFull("202.96.134.133"); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Lookup("202.96.134.133"); err != nil {
			t.Fatal(err)
		}
	}
	if up.hits.Load() != 1 {
		t.Fatalf("expected one upstream request thanks to cache, got %d", up.hits.Load())
	}
}

func TestGeoIPLookupFullPrefersCoordinates(t *testing.T) {
	noCoords := newFakeGeoUpstream(t, bodyNoCoords)
	withCoords := newFakeGeoUpstream(t, bodyShenzhen)
	svc := newTestGeoService(t, noCoords.provider("plain", false), withCoords.provider("coords", true))

	full, err := svc.LookupFull("202.96.134.133")
	if err != nil {
		t.Fatal(err)
	}
	if full.Latitude == "" || full.Longitude == "" {
		t.Fatalf("expected coordinates, got %+v", full)
	}
	if noCoords.hits.Load() != 0 {
		t.Fatalf("provider without coordinates should come last for LookupFull, hits=%d", noCoords.hits.Load())
	}
}

func TestGeoIPLookupFullFallsBackToPartial(t *testing.T) {
	noCoords := newFakeGeoUpstream(t, bodyNoCoords)
	svc := newTestGeoService(t, noCoords.provider("plain", false))

	full, err := svc.LookupFull("202.96.134.133")
	if err != nil {
		t.Fatalf("partial result should be returned when nothing better exists: %v", err)
	}
	if full.City != "深圳" {
		t.Fatalf("unexpected partial result %+v", full)
	}
}

func TestGeoIPAllFailedReturnsError(t *testing.T) {
	a := newFakeGeoUpstream(t, bodyShenzhen)
	a.fail.Store(true)
	svc := newTestGeoService(t, a.provider("a", true))

	loc, err := svc.Lookup("202.96.134.133")
	if err == nil || loc != "未知" || !strings.Contains(err.Error(), "a:") {
		t.Fatalf("Lookup = %q, %v", loc, err)
	}
}

func TestGeoProviderParsers(t *testing.T) {
	cases := []struct {
		name   string
		parse  func([]byte) (*GeoIPResult, error)
		body   string
		want   string // formatGeoLocation 结果
		coords bool
		noData bool
	}{
		{name: "bilibili", parse: parseBilibiliGeo, body: bodyShenzhen, want: "广东 深圳", coords: true},
		{name: "bilibili-overseas", parse: parseBilibiliGeo, body: `{"code":0,"data":{"addr":"8.8.8.8","country":"GOOGLE.COM","province":"GOOGLE.COM","city":"","latitude":"","longitude":""}}`, noData: true},
		{name: "bilibili-ipv6-country-only", parse: parseBilibiliGeo, body: `{"code":0,"data":{"addr":"2400:3200::1","country":"中国","province":"中国","city":"","latitude":"36.894402","longitude":"104.166"}}`, want: "中国", coords: true},
		{name: "ip9", parse: parseIP9Geo, body: `{"ret":200,"data":{"ip":"61.139.2.69","country":"中国","prov":"四川","city":"成都","isp":"中国电信/DNS","lng":"104.06","lat":"30.67"}}`, want: "四川 成都", coords: true},
		{name: "ip9-reserved", parse: parseIP9Geo, body: `{"ret":200,"data":{"ip":"192.168.1.1","country":"保留","prov":"","city":"","lng":"","lat":""}}`, noData: true},
		{name: "ipwho.is", parse: parseIPWhoIsGeo, body: `{"ip":"61.139.2.69","success":true,"country":"中国","region":"四川省","city":"成都","latitude":30.6666745,"longitude":104.0666718,"connection":{"isp":"Chinanet"}}`, want: "四川 成都", coords: true},
		{name: "ipwho.is-reserved", parse: parseIPWhoIsGeo, body: `{"ip":"192.168.1.1","success":false,"message":"Reserved range"}`, noData: true},
		{name: "ip-api.com", parse: parseIPAPIComGeo, body: `{"status":"success","country":"中華人民共和國","regionName":"四川省","city":"成都市","lat":30.5728,"lon":104.0668,"isp":"Chinanet","query":"61.139.2.69"}`, want: "四川 成都", coords: true},
		{name: "ip-api.com-overseas", parse: parseIPAPIComGeo, body: `{"status":"success","country":"美国","regionName":"弗吉尼亚州","city":"Ashburn","lat":39.03,"lon":-77.5,"isp":"Google LLC","query":"8.8.8.8"}`, want: "弗吉尼亚州 Ashburn", coords: true},
		{name: "ip-api.com-private", parse: parseIPAPIComGeo, body: `{"status":"fail","message":"private range","query":"192.168.1.1"}`, noData: true},
		{name: "mir6", parse: parseMir6Geo, body: `{"code":200,"msg":"success","data":{"ip":"202.96.134.133","country":"中国","province":"广东省","city":"深圳市","isp":"中国电信"}}`, want: "广东 深圳"},
		{name: "mir6-anycast", parse: parseMir6Geo, body: `{"code":200,"msg":"success","data":{"ip":"2001:4860:4860::8888","country":"全球任播地址","province":"","city":""}}`, noData: true},
		{name: "internetdata", parse: parseInternetDataGeo, body: bodyInternetDataGoogle, want: "United States"},
		{name: "internetdata-bogon", parse: parseInternetDataGeo, body: bodyInternetDataBogon, noData: true},
		{name: "autonomous-region", parse: parseIPWhoIsGeo, body: `{"ip":"1.1.1.1","success":true,"country":"中国","region":"广西壮族自治区","city":"南宁市","latitude":22.8,"longitude":108.3}`, want: "广西 南宁", coords: true},
		{name: "municipality", parse: parseIP9Geo, body: `{"ret":200,"data":{"ip":"240c::6666","country":"中国","prov":"北京市","city":"北京市","lng":"116.41","lat":"39.90"}}`, want: "北京", coords: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := tc.parse([]byte(tc.body))
			if err == nil {
				r, err = finalizeGeoResult(r, "1.2.3.4")
			}
			if tc.noData {
				if err == nil {
					t.Fatalf("expected no-data error, got %+v", r)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := formatGeoLocation(r); got != tc.want {
				t.Fatalf("location = %q, want %q (%+v)", got, tc.want, r)
			}
			if hasGeoCoords(r) != tc.coords {
				t.Fatalf("coords = %v, want %v (%+v)", hasGeoCoords(r), tc.coords, r)
			}
		})
	}
}

func TestParseInternetDataGeoUsesASNNameAsISP(t *testing.T) {
	r, err := parseInternetDataGeo([]byte(bodyInternetDataGoogle))
	if err != nil {
		t.Fatal(err)
	}
	if r.Country != "United States" || r.ISP != "Google LLC" || r.Province != "" || r.City != "" || hasGeoCoords(r) {
		t.Fatalf("unexpected result %+v", r)
	}
}

func TestGeoIPFallbackProviderOnlyWhenOthersFail(t *testing.T) {
	fb := newFakeGeoUpstream(t, bodyCountryOnly)
	main := newFakeGeoUpstream(t, bodyShenzhen)
	fbProvider := fb.provider("fallback", false)
	fbProvider.fallback = true
	// 兜底数据源排在列表最前，也不应被轮询到
	svc := newTestGeoService(t, fbProvider, main.provider("main", true))

	for i := 0; i < 4; i++ {
		if loc, err := svc.Lookup(fmt.Sprintf("202.96.134.%d", i+1)); err != nil || loc != "广东 深圳" {
			t.Fatalf("Lookup %d = %q, %v", i, loc, err)
		}
		if full, err := svc.LookupFull(fmt.Sprintf("202.96.135.%d", i+1)); err != nil || full.City != "深圳" {
			t.Fatalf("LookupFull %d = %+v, %v", i, full, err)
		}
	}
	if fb.hits.Load() != 0 {
		t.Fatalf("fallback provider should not be queried while others answer, hits=%d", fb.hits.Load())
	}

	main.fail.Store(true)
	loc, err := svc.Lookup("202.96.134.200")
	if err != nil || loc != "中国" {
		t.Fatalf("fallback provider should answer once the others fail: %q, %v", loc, err)
	}
	if fb.hits.Load() != 1 {
		t.Fatalf("expected one fallback request, got %d", fb.hits.Load())
	}
}

// 已有可用的部分结果时，仅到国家级的兜底数据源无法改善它，不应再收到访客 IP
func TestGeoIPFallbackSkippedWhenPartialResultExists(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		lookup func(svc *smartGeoIPService, ip string) (string, error)
		want   string
	}{
		{name: "Lookup 只有国家", body: bodyCountryOnly, want: "中国", lookup: func(svc *smartGeoIPService, ip string) (string, error) {
			return svc.Lookup(ip)
		}},
		{name: "LookupFull 有城市无经纬度", body: bodyNoCoords, want: "深圳", lookup: func(svc *smartGeoIPService, ip string) (string, error) {
			full, err := svc.LookupFull(ip)
			if err != nil {
				return "", err
			}
			return full.City, nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			main := newFakeGeoUpstream(t, tc.body)
			fb := newFakeGeoUpstream(t, bodyCountryOnly)
			fbProvider := fb.provider("fallback", false)
			fbProvider.fallback = true
			svc := newTestGeoService(t, main.provider("main", true), fbProvider)

			const ip = "202.96.134.133"
			if got, err := tc.lookup(svc, ip); err != nil || got != tc.want {
				t.Fatalf("lookup = %q, %v, want %q", got, err, tc.want)
			}
			// 之后常规数据源全部失败，缓存中的部分结果仍优于兜底数据源的国家
			main.fail.Store(true)
			if got, err := tc.lookup(svc, ip); err != nil || got != tc.want {
				t.Fatalf("lookup from cached partial = %q, %v, want %q", got, err, tc.want)
			}
			if fb.hits.Load() != 0 {
				t.Fatalf("fallback provider must not be queried when a partial result exists, hits=%d", fb.hits.Load())
			}
		})
	}
}

// 刷新失败的请求返回得更晚时，不能用开始时读到的旧缓存覆盖并发请求刚写入的经纬度
func TestGeoIPLateFailureKeepsNewerCoordinates(t *testing.T) {
	const ip = "202.96.134.133"
	var hits atomic.Int32
	arrived, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1: // 写入有城市、无经纬度的缓存
			fmt.Fprint(w, bodyNoCoords)
		case 2: // 先发起的刷新：等并发请求写入缓存后才失败
			close(arrived)
			<-release
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			fmt.Fprint(w, bodyShenzhen)
		}
	}))
	t.Cleanup(server.Close)
	regular := geoProvider{
		name:      "main",
		hasCoords: true,
		buildURL:  func(ip string) string { return server.URL + "/?ip=" + ip },
		parse:     parseBilibiliGeo,
	}
	fb := newFakeGeoUpstream(t, bodyCountryOnly)
	fbProvider := fb.provider("fallback", false)
	fbProvider.fallback = true
	svc := newTestGeoService(t, regular, fbProvider)

	if _, err := svc.Lookup(ip); err != nil {
		t.Fatalf("seeding the cache failed: %v", err)
	}
	type lookup struct {
		result *GeoIPResult
		err    error
	}
	late := make(chan lookup, 1)
	go func() {
		result, err := svc.LookupFull(ip)
		late <- lookup{result, err}
	}()
	<-arrived
	fresh, err := svc.LookupFull(ip)
	close(release)
	if err != nil || !hasGeoCoords(fresh) {
		t.Fatalf("concurrent lookup = %+v, %v, want coordinates", fresh, err)
	}
	if got := <-late; got.err != nil || got.result.City != "深圳" {
		t.Fatalf("late failed lookup = %+v, %v, want the cached city", got.result, got.err)
	}

	cached := svc.loadCache(t.Context(), ip)
	if cached == nil || !hasGeoCoords(cached) {
		t.Fatalf("late failure overwrote the newer coordinates, cached = %+v", cached)
	}
	if fb.hits.Load() != 0 {
		t.Fatalf("fallback hits=%d, want 0", fb.hits.Load())
	}
}

// 刷新失败时直接返回缓存值，不回写，缓存项保持原有的过期时间
func TestGeoIPFailedRefreshKeepsCacheExpiry(t *testing.T) {
	const ip = "202.96.134.133"
	main := newFakeGeoUpstream(t, bodyNoCoords)
	fb := newFakeGeoUpstream(t, bodyCountryOnly)
	fbProvider := fb.provider("fallback", false)
	fbProvider.fallback = true
	svc := newTestGeoService(t, main.provider("main", true), fbProvider)
	expiry := func() time.Time {
		item, ok := svc.cacheSvc.(*memoryCacheService).data.Load(geoCacheKeyPrefix + ip)
		if !ok {
			t.Fatal("cache entry is missing")
		}
		return item.(*cacheItem).expiration
	}

	if _, err := svc.Lookup(ip); err != nil {
		t.Fatalf("seeding the cache failed: %v", err)
	}
	want := expiry()
	main.fail.Store(true)
	for i := 0; i < 2; i++ {
		full, err := svc.LookupFull(ip)
		if err != nil || full.City != "深圳" {
			t.Fatalf("failed refresh %d = %+v, %v, want the cached city", i, full, err)
		}
		if got := expiry(); !got.Equal(want) {
			t.Fatalf("failed refresh %d moved the expiry from %s to %s", i, want, got)
		}
	}
	if fb.hits.Load() != 0 {
		t.Fatalf("fallback hits=%d, want 0", fb.hits.Load())
	}
}

func TestGeoIPRotationStaysEvenWithFallback(t *testing.T) {
	const regular, rounds = 5, 6
	fb := newFakeGeoUpstream(t, bodyCountryOnly)
	fbProvider := fb.provider("fallback", false)
	fbProvider.fallback = true
	providers := []geoProvider{fbProvider}
	upstreams := make([]*fakeGeoUpstream, regular)
	for i := range upstreams {
		upstreams[i] = newFakeGeoUpstream(t, bodyShenzhen)
		providers = append(providers, upstreams[i].provider(fmt.Sprintf("p%d", i), true))
	}
	svc := newTestGeoService(t, providers...)

	for i := 0; i < regular*rounds; i++ {
		if _, err := svc.Lookup(fmt.Sprintf("202.96.134.%d", i+1)); err != nil {
			t.Fatalf("Lookup %d failed: %v", i, err)
		}
	}
	for i, u := range upstreams {
		if u.hits.Load() != rounds {
			t.Errorf("p%d hits=%d, want %d", i, u.hits.Load(), rounds)
		}
	}
	if fb.hits.Load() != 0 {
		t.Errorf("fallback hits=%d, want 0", fb.hits.Load())
	}
}

// TestGeoIPLiveProviders 实际请求内置的公共数据源，确认每个都可用。
// 默认跳过，运行方式：GEOIP_LIVE_TEST=1 go test ./pkg/service/utility -run TestGeoIPLiveProviders -v
func TestGeoIPLiveProviders(t *testing.T) {
	if os.Getenv("GEOIP_LIVE_TEST") == "" {
		t.Skip("设置 GEOIP_LIVE_TEST=1 以运行真实接口测试")
	}
	ips := []string{"202.96.134.133", "61.139.2.69", "2400:3200::1"}
	for _, p := range defaultGeoProviders() {
		t.Run(p.name, func(t *testing.T) {
			svc := newTestGeoService(t, p)
			for _, ip := range ips {
				full, err := svc.LookupFull(ip)
				if err != nil {
					t.Errorf("%s 查询 %s 失败: %v", p.name, ip, err)
					continue
				}
				t.Logf("%-10s %-15s => %s | lat=%s lon=%s isp=%s", p.name, ip, formatGeoLocation(full), full.Latitude, full.Longitude, full.ISP)
			}
		})
	}
	t.Run("rotation", func(t *testing.T) {
		svc := newTestGeoService(t, defaultGeoProviders()...)
		for _, ip := range []string{"202.96.134.133", "61.139.2.69", "2400:3200::1", "8.8.8.8", "2001:4860:4860::8888", "1.1.1.1"} {
			full, err := svc.LookupFull(ip)
			if err != nil {
				t.Errorf("轮询查询 %s 失败: %v", ip, err)
				continue
			}
			t.Logf("%-22s => %s | lat=%s lon=%s", ip, formatGeoLocation(full), full.Latitude, full.Longitude)
		}
	})
}
