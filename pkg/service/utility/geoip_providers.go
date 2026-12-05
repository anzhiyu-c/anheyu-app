/*
 * @Description: 内置的免 Key 公共 IP 定位数据源及各自的响应解析、结果归一化。
 * @Author: 安知鱼
 * @Date: 2026-11-30 17:30:00
 * @LastEditTime: 2026-11-30 17:30:00
 * @LastEditors: 安知鱼
 */
package utility

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// geoProvider 描述一个免 Key 的公共 IP 定位数据源。
type geoProvider struct {
	name      string
	hasCoords bool // 是否返回经纬度（天气组件依赖）
	fallback  bool // 仅兜底：排在所有常规数据源之后，其他数据源都没有给出完整结果时才会用到
	buildURL  func(ip string) string
	parse     func(body []byte) (*GeoIPResult, error)
}

// defaultGeoProviders 返回内置数据源列表。均为免 Key 接口，支持 IPv4/IPv6，除 internetdata 外返回中文地名：
//   - bilibili：国内 IP 精度高、速度快，境外 IP 质量差（会被判定为无数据后转下一个）
//   - ip9：国内 IP 与 IPv6 覆盖好，境外 IP 仅到国家级
//   - ipwho.is / ip-api.com：境外 IP 覆盖好，lang=zh-CN 返回中文（部分为繁体或英文）
//   - mir6：无经纬度，仅用于归属地展示兜底
//   - internetdata：免 Key 仅到国家级（英文国家名），ASN 名称作为运营商，无经纬度；只在其他数据源都失败时兜底
func defaultGeoProviders() []geoProvider {
	return []geoProvider{
		{
			name:      "bilibili",
			hasCoords: true,
			buildURL: func(ip string) string {
				return "https://api.live.bilibili.com/ip_service/v1/ip_service/get_ip_addr?ip=" + url.QueryEscape(ip)
			},
			parse: parseBilibiliGeo,
		},
		{
			name:      "ip9",
			hasCoords: true,
			buildURL: func(ip string) string {
				return "https://ip9.com.cn/get?ip=" + url.QueryEscape(ip)
			},
			parse: parseIP9Geo,
		},
		{
			name:      "ipwho.is",
			hasCoords: true,
			buildURL: func(ip string) string {
				return "https://ipwho.is/" + url.PathEscape(ip) + "?lang=zh-CN&fields=success,message,ip,country,region,city,latitude,longitude,connection.isp"
			},
			parse: parseIPWhoIsGeo,
		},
		{
			name:      "ip-api.com",
			hasCoords: true,
			buildURL: func(ip string) string {
				// 免费版仅支持 HTTP，限 45 次/分钟
				return "http://ip-api.com/json/" + url.PathEscape(ip) + "?lang=zh-CN&fields=status,message,query,country,regionName,city,isp,lat,lon"
			},
			parse: parseIPAPIComGeo,
		},
		{
			name:      "mir6",
			hasCoords: false,
			buildURL: func(ip string) string {
				return "https://api.mir6.com/api/ip_json?ip=" + url.QueryEscape(ip)
			},
			parse: parseMir6Geo,
		},
		{
			name:      "internetdata",
			hasCoords: false,
			fallback:  true,
			buildURL: func(ip string) string {
				return "https://api.internetdata.io/" + url.PathEscape(ip)
			},
			parse: parseInternetDataGeo,
		},
	}
}

func parseBilibiliGeo(body []byte) (*GeoIPResult, error) {
	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Addr      string `json:"addr"`
			Country   string `json:"country"`
			Province  string `json:"province"`
			City      string `json:"city"`
			ISP       string `json:"isp"`
			Latitude  string `json:"latitude"`
			Longitude string `json:"longitude"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("业务错误码 %d: %s", resp.Code, resp.Message)
	}
	// 境外或任播地址会把域名（如 GOOGLE.COM）当作国家返回
	if strings.Contains(resp.Data.Country, ".") {
		return nil, fmt.Errorf("%w: %s", errGeoNoData, resp.Data.Country)
	}
	return &GeoIPResult{
		IP:        resp.Data.Addr,
		Country:   resp.Data.Country,
		Province:  resp.Data.Province,
		City:      resp.Data.City,
		ISP:       resp.Data.ISP,
		Latitude:  resp.Data.Latitude,
		Longitude: resp.Data.Longitude,
	}, nil
}

func parseIP9Geo(body []byte) (*GeoIPResult, error) {
	var resp struct {
		Ret  int `json:"ret"`
		Data struct {
			IP      string `json:"ip"`
			Country string `json:"country"`
			Prov    string `json:"prov"`
			City    string `json:"city"`
			ISP     string `json:"isp"`
			Lng     string `json:"lng"`
			Lat     string `json:"lat"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}
	if resp.Ret != 200 {
		return nil, fmt.Errorf("业务错误码 %d", resp.Ret)
	}
	if resp.Data.Country == "保留" {
		return nil, fmt.Errorf("%w: 保留地址", errGeoNoData)
	}
	return &GeoIPResult{
		IP:        resp.Data.IP,
		Country:   resp.Data.Country,
		Province:  resp.Data.Prov,
		City:      resp.Data.City,
		ISP:       resp.Data.ISP,
		Latitude:  resp.Data.Lat,
		Longitude: resp.Data.Lng,
	}, nil
}

func parseIPWhoIsGeo(body []byte) (*GeoIPResult, error) {
	var resp struct {
		Success    bool     `json:"success"`
		Message    string   `json:"message"`
		IP         string   `json:"ip"`
		Country    string   `json:"country"`
		Region     string   `json:"region"`
		City       string   `json:"city"`
		Latitude   *float64 `json:"latitude"`
		Longitude  *float64 `json:"longitude"`
		Connection struct {
			ISP string `json:"isp"`
		} `json:"connection"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}
	if !resp.Success {
		return nil, geoFailMessageError(resp.Message)
	}
	return &GeoIPResult{
		IP:        resp.IP,
		Country:   resp.Country,
		Province:  resp.Region,
		City:      resp.City,
		ISP:       resp.Connection.ISP,
		Latitude:  formatGeoCoord(resp.Latitude),
		Longitude: formatGeoCoord(resp.Longitude),
	}, nil
}

func parseIPAPIComGeo(body []byte) (*GeoIPResult, error) {
	var resp struct {
		Status     string   `json:"status"`
		Message    string   `json:"message"`
		Query      string   `json:"query"`
		Country    string   `json:"country"`
		RegionName string   `json:"regionName"`
		City       string   `json:"city"`
		ISP        string   `json:"isp"`
		Lat        *float64 `json:"lat"`
		Lon        *float64 `json:"lon"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}
	if resp.Status != "success" {
		return nil, geoFailMessageError(resp.Message)
	}
	return &GeoIPResult{
		IP:        resp.Query,
		Country:   resp.Country,
		Province:  resp.RegionName,
		City:      resp.City,
		ISP:       resp.ISP,
		Latitude:  formatGeoCoord(resp.Lat),
		Longitude: formatGeoCoord(resp.Lon),
	}, nil
}

func parseMir6Geo(body []byte) (*GeoIPResult, error) {
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			IP       string `json:"ip"`
			Country  string `json:"country"`
			Province string `json:"province"`
			City     string `json:"city"`
			ISP      string `json:"isp"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}
	if resp.Code != 200 {
		return nil, fmt.Errorf("业务错误码 %d: %s", resp.Code, resp.Msg)
	}
	// 任播、局域网等地址会把描述文字当作国家返回
	if strings.Contains(resp.Data.Country, "任播") || strings.Contains(resp.Data.Country, "局域网") {
		return nil, fmt.Errorf("%w: %s", errGeoNoData, resp.Data.Country)
	}
	return &GeoIPResult{
		IP:       resp.Data.IP,
		Country:  resp.Data.Country,
		Province: resp.Data.Province,
		City:     resp.Data.City,
		ISP:      resp.Data.ISP,
	}, nil
}

func parseInternetDataGeo(body []byte) (*GeoIPResult, error) {
	var resp struct {
		IP       string `json:"ip"`
		IsBogon  bool   `json:"is_bogon"`
		Location struct {
			CountryName string `json:"country_name"`
		} `json:"location"`
		ASN struct {
			Name string `json:"name"`
		} `json:"asn"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}
	if resp.IsBogon {
		return nil, fmt.Errorf("%w: 保留地址", errGeoNoData)
	}
	return &GeoIPResult{
		IP:      resp.IP,
		Country: resp.Location.CountryName,
		ISP:     resp.ASN.Name,
	}, nil
}

// geoFailMessageError 把 "保留地址/无效IP" 类失败识别为无数据，其余（如限流）视为数据源不可用。
func geoFailMessageError(message string) error {
	lower := strings.ToLower(message)
	if strings.Contains(lower, "range") || strings.Contains(lower, "invalid") {
		return fmt.Errorf("%w: %s", errGeoNoData, message)
	}
	return fmt.Errorf("查询失败: %s", message)
}

func formatGeoCoord(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}

// cnCountryAliases 统一中国的不同写法（ip-api.com 偶尔返回繁体全称）
var cnCountryAliases = map[string]string{
	"中华人民共和国": "中国",
	"中華人民共和國": "中国",
}

// cnRegionAliases 自治区、特别行政区统一为简称
var cnRegionAliases = map[string]string{
	"内蒙古自治区":   "内蒙古",
	"广西壮族自治区":  "广西",
	"西藏自治区":    "西藏",
	"宁夏回族自治区":  "宁夏",
	"新疆维吾尔自治区": "新疆",
	"香港特别行政区":  "香港",
	"澳门特别行政区":  "澳门",
}

// normalizeCNRegionName 去掉 "省"/"市" 后缀并统一自治区简称，使各数据源输出一致（如 "广东省"→"广东"）。
func normalizeCNRegionName(name string) string {
	if alias, ok := cnRegionAliases[name]; ok {
		return alias
	}
	for _, suffix := range []string{"省", "市"} {
		if strings.HasSuffix(name, suffix) && utf8.RuneCountInString(name) > 2 {
			return strings.TrimSuffix(name, suffix)
		}
	}
	return name
}

// finalizeGeoResult 归一化各数据源的结果，并在没有任何位置字段时返回 errGeoNoData。
func finalizeGeoResult(r *GeoIPResult, ip string) (*GeoIPResult, error) {
	r.IP = ip
	r.Country = strings.TrimSpace(r.Country)
	if alias, ok := cnCountryAliases[r.Country]; ok {
		r.Country = alias
	}
	r.Province = strings.TrimSpace(r.Province)
	r.City = strings.TrimSpace(r.City)
	r.ISP = strings.TrimSpace(r.ISP)
	if r.Province == r.Country {
		r.Province = ""
	}
	if r.Country == "中国" {
		r.Province = normalizeCNRegionName(r.Province)
		r.City = normalizeCNRegionName(r.City)
	}
	r.Latitude = strings.TrimSpace(r.Latitude)
	r.Longitude = strings.TrimSpace(r.Longitude)
	if !validGeoCoord(r.Latitude, 90) || !validGeoCoord(r.Longitude, 180) {
		r.Latitude, r.Longitude = "", ""
	}
	if r.Country == "" && r.Province == "" && r.City == "" {
		return nil, fmt.Errorf("%w: 响应中没有位置字段", errGeoNoData)
	}
	return r, nil
}

func validGeoCoord(v string, limit float64) bool {
	f, err := strconv.ParseFloat(v, 64)
	return err == nil && f >= -limit && f <= limit
}
