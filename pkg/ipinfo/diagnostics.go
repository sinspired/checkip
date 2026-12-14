package ipinfo

import (
	"net/url"
	"strings"
)

// GeoIPDiagnostics 记录本次 IP/GeoIP 判定实际走过的来源和阶段，适合在检测结果冲突时输出诊断日志。
// 只记录 API 主机名，不记录查询参数、API Key 或完整 URL。
type GeoIPDiagnostics struct {
	IPAPISource    string   `json:"ip_api_source,omitempty"`
	IPAPIAttempts  []string `json:"ip_api_attempts,omitempty"`
	GeoAPISource   string   `json:"geo_api_source,omitempty"`
	GeoAPIAttempts []string `json:"geo_api_attempts,omitempty"`
	GeoLookupStage string   `json:"geo_lookup_stage,omitempty"`
	CountrySource  string   `json:"country_source,omitempty"`
	MaxMindCountry string   `json:"maxmind_country,omitempty"`
	GeoAPICountry  string   `json:"geo_api_country,omitempty"`
	IP             string   `json:"ip,omitempty"`
	IsCDN          bool     `json:"is_cdn"`
	CFTraceRegion  string   `json:"cf_trace_region,omitempty"`
	CFTraceIP      string   `json:"cf_trace_ip,omitempty"`
	ISPSource      string   `json:"isp_source,omitempty"`
	ISPAPIAttempts []string `json:"isp_api_attempts,omitempty"`
	ISPCountry     string   `json:"isp_country,omitempty"`
	ISPType        string   `json:"isp_type,omitempty"`
}

// APIHost 仅返回 API 主机名，避免日志暴露 URL 查询参数、凭据或路径中的 IP。
func APIHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "custom-api"
	}
	return strings.ToLower(u.Hostname())
}

func (c *Client) isCountryExcluded(code string) bool {
	_, ok := c.excludedCountryCodes[strings.ToUpper(strings.TrimSpace(code))]
	return ok
}

// appendUniqueISPAttempts 合并 ISP provider 名称，不重复记录同一来源。
func appendUniqueISPAttempts(dst []string, values ...string) []string {
	seen := make(map[string]struct{}, len(dst)+len(values))
	for _, value := range dst {
		seen[value] = struct{}{}
	}
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		dst = append(dst, value)
	}
	return dst
}
