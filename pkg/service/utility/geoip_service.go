/*
 * @Description: IP地理位置查询服务。在内置的多个免 Key 公共接口之间轮询，并自动故障转移。
 * @Author: 安知鱼
 * @Date: 2025-07-25 16:15:59
 * @LastEditTime: 2026-11-30 17:30:00
 * @LastEditors: 安知鱼
 */
package utility

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// geoLookupBudget 单次查询（含故障转移）的总耗时上限，避免评论等同步流程被拖慢
	geoLookupBudget = 10 * time.Second
	// geoProviderTimeout 单个数据源的请求超时（境外数据源从国内访问常需 1~3 秒）
	geoProviderTimeout = 4 * time.Second
	// geoProviderCooldown 数据源请求失败后的冷却时间，冷却期内优先使用其他数据源
	geoProviderCooldown = 2 * time.Minute
	// geoCacheTTL 完整结果的缓存时间（IP 归属地变化很慢）
	geoCacheTTL = 24 * time.Hour
	// geoPartialCacheTTL 不完整结果（缺城市或经纬度）的缓存时间，便于稍后用更好的数据源补全
	geoPartialCacheTTL = time.Hour
	// geoCacheKeyPrefix 缓存键前缀
	geoCacheKeyPrefix = "geoip:v1:"
	// geoMaxResponseBytes 第三方响应体读取上限
	geoMaxResponseBytes = 64 << 10
	// geoUserAgent 请求第三方接口时使用的通用 UA
	geoUserAgent = "Mozilla/5.0 (compatible; AnHeYu-GeoIP/1.0)"
	// geoLANLabel 内网 IP 的归属地标记，前端天气组件依赖该值回退到默认坐标
	geoLANLabel = "局域网"
)

// errGeoNoData 表示数据源可用，但对该 IP 没有可用的位置数据（不触发冷却）
var errGeoNoData = errors.New("数据源无该IP的有效位置数据")

// GeoIPService 定义了 IP 地理位置查询服务的统一接口。
type GeoIPService interface {
	// Lookup 查询 IP 地址用于展示的归属地（如 "广东 深圳"）
	Lookup(ipString string) (location string, err error)
	// LookupFull 查询 IP 地址的完整地理位置信息（包含经纬度）
	LookupFull(ipString string) (*GeoIPResult, error)
	Close()
}

// GeoIPResult 完整的 IP 地理位置查询结果（各数据源统一归一化为该结构）
type GeoIPResult struct {
	IP        string `json:"ip"`
	Country   string `json:"country"`
	Province  string `json:"province"`
	City      string `json:"city"`
	ISP       string `json:"isp"`
	Latitude  string `json:"latitude"`
	Longitude string `json:"longitude"`
	Address   string `json:"address"` // 详细地址（内置数据源暂不提供，保留字段以兼容前端）
}

// geoProviderState 为内置数据源附加运行时健康状态
type geoProviderState struct {
	geoProvider
	cooldownUntil atomic.Int64 // UnixNano，0 表示未冷却
}

func (p *geoProviderState) coolingDown(now time.Time) bool {
	return now.UnixNano() < p.cooldownUntil.Load()
}

// smartGeoIPService 先查缓存，再在内置公共数据源之间轮询。
type smartGeoIPService struct {
	cacheSvc   CacheService
	httpClient *http.Client
	providers  []*geoProviderState // 常规数据源，参与轮询
	fallbacks  []*geoProviderState // 仅兜底的数据源，不参与轮询
	cursor     atomic.Uint64       // 轮询游标，每次查询后移一位，使请求均匀分摊到各常规数据源
}

// NewGeoIPService 创建 IP 定位服务，内置数据源见 defaultGeoProviders。
func NewGeoIPService(cacheSvc CacheService) GeoIPService {
	return newGeoIPServiceWithProviders(cacheSvc, &http.Client{Timeout: geoProviderTimeout}, defaultGeoProviders())
}

func newGeoIPServiceWithProviders(cacheSvc CacheService, client *http.Client, providers []geoProvider) *smartGeoIPService {
	s := &smartGeoIPService{
		cacheSvc:   cacheSvc,
		httpClient: client,
		providers:  make([]*geoProviderState, 0, len(providers)),
	}
	for _, p := range providers {
		state := &geoProviderState{geoProvider: p}
		if p.fallback {
			s.fallbacks = append(s.fallbacks, state)
		} else {
			s.providers = append(s.providers, state)
		}
	}
	return s
}

// Lookup 返回用于展示的归属地字符串（如 "广东 深圳"），失败时返回 "未知" 和错误。
func (s *smartGeoIPService) Lookup(ipStr string) (string, error) {
	result, err := s.resolve(ipStr, false)
	if err != nil {
		log.Printf("[IP属地查询] 查询失败 - IP: %s, 错误: %v", ipStr, err)
		return "未知", err
	}
	location := formatGeoLocation(result)
	if location == "" {
		return "未知", fmt.Errorf("IP %s 的查询结果中未包含位置信息", ipStr)
	}
	return location, nil
}

// LookupFull 返回完整的位置信息，优先返回带经纬度的结果（天气组件依赖经纬度）。
func (s *smartGeoIPService) LookupFull(ipStr string) (*GeoIPResult, error) {
	result, err := s.resolve(ipStr, true)
	if err != nil {
		log.Printf("[IP属地查询-完整] 查询失败 - IP: %s, 错误: %v", ipStr, err)
		return nil, err
	}
	return result, nil
}

// Close 在这个实现中不需要做任何事，但为了满足接口要求而保留。
func (s *smartGeoIPService) Close() {}

// resolve 是统一的查询流程：内网短路 -> 缓存 -> 内置数据源轮询。
func (s *smartGeoIPService) resolve(ipStr string, needCoords bool) (*GeoIPResult, error) {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return nil, fmt.Errorf("无效的IP地址: %q", ipStr)
	}
	ipText := ip.String()

	if isLANIP(ip) {
		return &GeoIPResult{IP: ipText, Country: geoLANLabel, Province: geoLANLabel}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), geoLookupBudget)
	defer cancel()

	cached := s.loadCache(ctx, ipText)
	if cached != nil && isGeoResultComplete(cached, needCoords) {
		return cached, nil
	}

	var partial *GeoIPResult
	var errs []error
	for _, p := range s.orderedProviders(needCoords) {
		// 已有可用的不完整结果（本次查到的或缓存中的）时，兜底数据源无法改善它，不再请求
		if p.fallback && (partial != nil || cached != nil) {
			break
		}
		if ctx.Err() != nil {
			errs = append(errs, fmt.Errorf("超出总查询时间 %s", geoLookupBudget))
			break
		}
		result, err := s.queryProvider(ctx, p, ipText)
		if err != nil {
			if !errors.Is(err, errGeoNoData) {
				p.cooldownUntil.Store(time.Now().Add(geoProviderCooldown).UnixNano())
				log.Printf("[IP属地查询] 数据源 %s 不可用，冷却 %s - IP: %s, 错误: %v", p.name, geoProviderCooldown, ipText, err)
			}
			errs = append(errs, fmt.Errorf("%s: %w", p.name, err))
			continue
		}
		if isGeoResultComplete(result, needCoords) {
			s.storeCache(ctx, ipText, result, geoCacheTTL)
			return result, nil
		}
		// 不完整的结果先留作兜底；需要经纬度时优先保留带经纬度的
		if partial == nil || (needCoords && !hasGeoCoords(partial) && hasGeoCoords(result)) {
			partial = result
		}
	}

	if partial != nil {
		s.storeCache(ctx, ipText, partial, geoPartialCacheTTL)
		return partial, nil
	}
	// 本次没有查到新数据：直接返回缓存值，不回写，以免覆盖并发请求写入的更完整结果或改动原有的过期时间
	if cached != nil {
		return cached, nil
	}
	return nil, fmt.Errorf("所有IP定位数据源均查询失败: %w", errors.Join(errs...))
}

// orderedProviders 生成本次查询的数据源顺序：常规数据源从轮询游标开始，健康的在前、冷却中的在后（兜底），
// needCoords 时把能返回经纬度的排在前面；仅兜底（fallback）的数据源不参与轮询，始终排在最后。
func (s *smartGeoIPService) orderedProviders(needCoords bool) []*geoProviderState {
	n := len(s.providers)
	if n == 0 {
		return s.fallbacks
	}
	start := int((s.cursor.Add(1) - 1) % uint64(n))
	now := time.Now()
	healthy := make([]*geoProviderState, 0, n+len(s.fallbacks))
	var cooling []*geoProviderState
	for i := 0; i < n; i++ {
		p := s.providers[(start+i)%n]
		if p.coolingDown(now) {
			cooling = append(cooling, p)
		} else {
			healthy = append(healthy, p)
		}
	}
	ordered := append(healthy, cooling...)
	if needCoords {
		slices.SortStableFunc(ordered, func(a, b *geoProviderState) int {
			return boolRank(!a.hasCoords) - boolRank(!b.hasCoords)
		})
	}
	return append(ordered, s.fallbacks...)
}

// queryProvider 请求单个内置数据源并归一化结果。
func (s *smartGeoIPService) queryProvider(ctx context.Context, p *geoProviderState, ip string) (*GeoIPResult, error) {
	body, err := s.fetch(ctx, p.buildURL(ip))
	if err != nil {
		return nil, err
	}
	result, err := p.parse(body)
	if err != nil {
		return nil, err
	}
	return finalizeGeoResult(result, ip)
}

// fetch 发起带超时的 GET 请求，仅接受 200 响应。
func (s *smartGeoIPService) fetch(ctx context.Context, reqURL string) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, geoProviderTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("创建请求失败: %w", err)
	}
	req.Header.Set("User-Agent", geoUserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("返回非 200 状态码: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, geoMaxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("读取响应体失败: %w", err)
	}
	return body, nil
}

func (s *smartGeoIPService) loadCache(ctx context.Context, ip string) *GeoIPResult {
	raw, err := s.cacheSvc.Get(ctx, geoCacheKeyPrefix+ip)
	if err != nil {
		log.Printf("[IP属地查询] 读取缓存失败 - IP: %s, 错误: %v", ip, err)
		return nil
	}
	if raw == "" {
		return nil
	}
	var result GeoIPResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		log.Printf("[IP属地查询] 解析缓存失败 - IP: %s, 错误: %v", ip, err)
		return nil
	}
	return &result
}

func (s *smartGeoIPService) storeCache(ctx context.Context, ip string, result *GeoIPResult, ttl time.Duration) {
	raw, err := json.Marshal(result)
	if err != nil {
		log.Printf("[IP属地查询] 序列化缓存失败 - IP: %s, 错误: %v", ip, err)
		return
	}
	if err := s.cacheSvc.Set(ctx, geoCacheKeyPrefix+ip, string(raw), ttl); err != nil {
		log.Printf("[IP属地查询] 写入缓存失败 - IP: %s, 错误: %v", ip, err)
	}
}

// isLANIP 判断是否为内网、回环、链路本地等无法定位的地址。
func isLANIP(ip net.IP) bool {
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

func hasGeoCoords(r *GeoIPResult) bool {
	return r.Latitude != "" && r.Longitude != ""
}

// isGeoResultComplete 判断结果是否足够好：
// 展示归属地至少需要省或市；天气定位需要城市和经纬度。
func isGeoResultComplete(r *GeoIPResult, needCoords bool) bool {
	if needCoords {
		return hasGeoCoords(r) && r.City != ""
	}
	return r.Province != "" || r.City != ""
}

// formatGeoLocation 按 "省 市" > "市" > "省" > "国家" 的优先级组装展示用归属地。
func formatGeoLocation(r *GeoIPResult) string {
	switch {
	case r.Province != "" && r.City != "" && r.Province != r.City:
		return r.Province + " " + r.City
	case r.City != "":
		return r.City
	case r.Province != "":
		return r.Province
	default:
		return r.Country
	}
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
