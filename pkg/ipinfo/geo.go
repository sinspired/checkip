// Package ipinfo 提供获取出口 IP 地址和地理位置信息的功能，主要通过 ipAPI、MaxMind 数据库和 geoAPI 进行查询，并包含 CDN 检测逻辑。
package ipinfo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"log/slog"

	"github.com/sinspired/checkip/internal/data"
)

// GetGeoIPData 获取出口 IP 地址和地理位置信息, ipAPI -> MaxMind -> geoAPI 兜底。
// 详细诊断由 GetGeoIPDataDetailed 提供。
func (c *Client) GetGeoIPData(resolveCtx context.Context) (IPData, error) {
	info, _, err := c.GetGeoIPDataDetailed(resolveCtx)
	return info, err
}

// GetGeoIPDataDetailed 在保持原有选择策略的同时，返回实际使用的 API 与 GeoIP 阶段。
func (c *Client) GetGeoIPDataDetailed(resolveCtx context.Context) (info IPData, diag GeoIPDiagnostics, err error) {
	stopped := resolveCtx.Err() != nil

	// 1) ipAPI 获取出口 IP；随机选择最多三个来源，避免无意义地遍历所有 API。
	if len(c.ipAPIs) > 0 {
		shuffledIPAPIs := shuffle(c.ipAPIs)

		// 若已收到停止信号，则只尝试前三个；否则全部尝试
		if stopped && len(shuffledIPAPIs) > 2 {
			shuffledIPAPIs = shuffledIPAPIs[:2]
		} else if len(shuffledIPAPIs) > 3 {
			shuffledIPAPIs = shuffledIPAPIs[:3]
		}

		// 当运行过程中收到停止信号时，从“检测到停止”的那一刻起，最多再尝试 3 次
		ipAPIsAttemptsSinceStop := 0
		for _, apiURL := range shuffledIPAPIs {
			// 运行中动态检测停止信号
			if !stopped {
				select {
				case <-resolveCtx.Done():
					stopped = true
					ipAPIsAttemptsSinceStop = 0
				default:
				}
			}
			// 若已停止且已尝试满 3 次，直接结束该循环
			if stopped && ipAPIsAttemptsSinceStop >= 3 {
				slog.Debug("收到停止信号后，ipAPI 最多只尝试三次，已达上限")
				break
			}

			diag.IPAPIAttempts = append(diag.IPAPIAttempts, APIHost(apiURL))
			temp, fetchErr := c.FetchExitIP(apiURL)
			if fetchErr == nil && (temp.IPv4 != "" || temp.IPv6 != "") {
				info = temp
				diag.IPAPISource = APIHost(apiURL)
				diag.GeoLookupStage = "ipAPI -> MaxMind"
				break
			}
			if stopped {
				ipAPIsAttemptsSinceStop++
			}
		}

		// 2) MaxMind 根据 ipAPI 返回的公网 IP 查询国家。
		if info.IPv4 != "" || info.IPv6 != "" {
			if _, mmErr := c.LookupGeoIPDataWithMMDB(&info); mmErr == nil && info.CountryCode != "" {
				diag.MaxMindCountry = info.CountryCode
				if !c.isCountryExcluded(info.CountryCode) {
					c.CheckCDN(&info)
					diag.CountrySource = "MaxMind"
					diag.GeoLookupStage = "ipAPI hit -> MaxMind hit"
					diag.IP = firstIP(info)
					diag.IsCDN = info.IsCDN
					return info, diag, nil
				}
				// 调用方明确排除该国家时继续尝试 geoAPI，不使用进程级环境变量。
				diag.GeoLookupStage = "ipAPI hit -> MaxMind country excluded"
			} else {
				diag.GeoLookupStage = "ipAPI hit -> MaxMind miss"
			}
		} else {
			diag.GeoLookupStage = "ipAPI miss"
		}
	} else {
		diag.GeoLookupStage = "ipAPI skipped"
	}

	// 3) geoAPI 兜底。若 IP 已由 ipAPI 取得而 geoAPI 只返回国家码，保留原 IP。
	if len(c.geoAPIs) > 0 {
		shuffledGeoAPIs := shuffle(c.geoAPIs)
		// 若已经停止，则只尝试前三个；否则全部尝试
		if stopped && len(shuffledGeoAPIs) > 2 {
			shuffledGeoAPIs = shuffledGeoAPIs[:2]
		} else if len(shuffledGeoAPIs) > 3 {
			shuffledGeoAPIs = shuffledGeoAPIs[:3]
		}
		geoAPIsAttemptsSinceStop := 0

		for _, apiURL := range shuffledGeoAPIs {
			// 动态检测停止信号
			if !stopped {
				select {
				case <-resolveCtx.Done():
					stopped = true
					geoAPIsAttemptsSinceStop = 0
				default:
				}
			}
			// 若已停止且已尝试满 3 次，结束循环
			if stopped && geoAPIsAttemptsSinceStop >= 3 {
				slog.Debug("收到停止信号后，geoAPI 最多只尝试三次，已达上限")
				break
			}

			diag.GeoAPIAttempts = append(diag.GeoAPIAttempts, APIHost(apiURL))
			temp, geoErr := c.FetchGeoIPData(apiURL)
			if geoErr == nil && temp.CountryCode != "" {
				if c.isCountryExcluded(temp.CountryCode) {
					if stopped {
						geoAPIsAttemptsSinceStop++
					}
					continue
				}

				if temp.IPv4 == "" && temp.IPv6 == "" {
					temp.IPv4, temp.IPv6 = info.IPv4, info.IPv6
				}
				info = temp
				diag.GeoAPISource = APIHost(apiURL)
				diag.GeoAPICountry = temp.CountryCode
				diag.CountrySource = "geoAPI"
				if diag.GeoLookupStage != "" {
					diag.GeoLookupStage += " -> "
				}
				diag.GeoLookupStage += "geoAPI hit"
				c.CheckCDN(&info)
				diag.IP = firstIP(info)
				diag.IsCDN = info.IsCDN
				return info, diag, nil
			}
			if stopped {
				geoAPIsAttemptsSinceStop++
			}
		}
		if len(diag.GeoAPIAttempts) > 0 {
			diag.GeoLookupStage += " -> geoAPI miss"
		}
	} else if diag.GeoLookupStage != "" {
		diag.GeoLookupStage += " -> geoAPI skipped"
	}

	// 4) 所有位置来源失败，但保留已经拿到的 IP，供上层使用 ISP API 或媒体交叉信号补齐。
	if info.IPv4 == "" && info.IPv6 == "" {
		if diag.GeoLookupStage == "" {
			diag.GeoLookupStage = "no IP API/GeoAPI source configured"
		}
		return IPData{}, diag, errors.New("所有 ipAPI 及 geoAPI 均未能获取到有效的 IP 地址，疑似网络断开")
	}
	c.CheckCDN(&info)
	diag.IP = firstIP(info)
	diag.IsCDN = info.IsCDN
	if diag.GeoLookupStage == "" {
		diag.GeoLookupStage = "IP 已获取，MaxMind/geoAPI 未取得位置"
	}
	return info, diag, errors.New("未能通过 MaxMind 或 geoAPI 获取到地理位置信息")
}

func firstIP(info IPData) string {
	if info.IPv4 != "" {
		return info.IPv4
	}
	return info.IPv6
}

// FetchExitIP 从指定的 URL 获取出口 IP 地址
func (c *Client) FetchExitIP(url string) (IPData, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6000*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		slog.Debug(fmt.Sprintf("GetExitIP 创建请求失败: %s, err: %v", url, err))
		return IPData{}, err
	}
	// TODO: 需要继续优化以减少拒绝概率
	for k, v := range apiCommonHeaders() {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		slog.Debug(fmt.Sprintf("GetExitIP 请求失败: %s, err: %v", url, err))
		return IPData{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		slog.Debug(fmt.Sprintf("GetExitIP 非200状态码: %s, code: %d", url, resp.StatusCode))
		return IPData{}, fmt.Errorf("status: %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Debug(fmt.Sprintf("GetExitIP 读取响应体失败: %s, err: %v", url, err))
		return IPData{}, err
	}

	// 去除 UTF-8 BOM 并裁剪空白
	bodyBytes = bytes.TrimPrefix(bodyBytes, []byte("\xef\xbb\xbf"))
	body := strings.TrimSpace(string(bodyBytes))

	// 如果返回的字符串长度小于 IPv4 或 IPv6 的最大可能长度
	if (len(body) <= 15 && strings.Contains(body, ".")) || (len(body) <= 39 && strings.Contains(body, ":")) {
		if ip := net.ParseIP(body); ip != nil {
			info := IPData{}
			if ip.To4() != nil {
				info.IPv4 = ip.String()
			} else {
				info.IPv6 = ip.String()
			}
			c.CheckCDN(&info)
			return info, nil
		}
	}

	var ipv4, ipv6 string

	// 使用“字符级扫描”从任意文本/HTML 中提取 IP,性能最好
	ipv4, ipv6 = ExtractIPStrings(body)

	if ipv4 == "" && ipv6 == "" {
		// 如果没有找到 IP，尝试解析 json 和 正则匹配
		contentType := resp.Header.Get("Content-Type")
		if strings.Contains(contentType, "application/json") {
			ipv4, ipv6 = getIPFromJSON(bodyBytes)
		} else {
			ipv4 = reIPv4.FindString(body)
			ipv6 = reIPv6.FindString(body)
		}
	}

	// 校验合法性
	if net.ParseIP(ipv4) == nil {
		ipv4 = ""
	}
	if net.ParseIP(ipv6) == nil {
		ipv6 = ""
	}

	info := IPData{IPv4: ipv4, IPv6: ipv6}
	if ipv4 != "" || ipv6 != "" {
		c.CheckCDN(&info)
		return info, nil
	}

	slog.Debug("IP API 响应中未找到公网 IP", "host", APIHost(url))
	return info, fmt.Errorf("%s 未获取到有效公网 IP", APIHost(url))
}

// LookupGeoIPDataWithMMDB 使用 MaxMind 数据库查找地理位置信息
func (c *Client) LookupGeoIPDataWithMMDB(info *IPData) (string, error) {
	if c.mmdb == nil {
		return "", fmt.Errorf("MaxMind 数据库未初始化")
	}

	ip := info.IPv4
	if ip == "" {
		ip = info.IPv6
	}
	ipAddr, err := netip.ParseAddr(ip)
	if err != nil {
		return "", fmt.Errorf("无效的 IP 地址: %s", ip)
	}

	var rec struct {
		Country struct {
			ISOCode string            `maxminddb:"iso_code"`
			Names   map[string]string `maxminddb:"names"`
		} `maxminddb:"country"`
		Continent struct {
			Code string `maxminddb:"code"`
		} `maxminddb:"continent"`
		City struct {
			Names map[string]string `maxminddb:"names"`
		} `maxminddb:"city"`
		Subdivisions []struct {
			ISOCode string            `maxminddb:"iso_code"`
			Names   map[string]string `maxminddb:"names"`
		} `maxminddb:"subdivisions"`
		Postal struct {
			Code string `maxminddb:"code"`
		} `maxminddb:"postal"`
		Location struct {
			Latitude  float64 `maxminddb:"latitude"`
			Longitude float64 `maxminddb:"longitude"`
			TimeZone  string  `maxminddb:"time_zone"`
			// AccuracyRadius uint16  `maxminddb:"accuracy_radius"`
		} `maxminddb:"location"`
	}

	if err := c.mmdb.Lookup(ipAddr).Decode(&rec); err != nil {
		return "", err
	}

	info.CountryCode = strings.ToUpper(rec.Country.ISOCode)
	info.CountryName = rec.Country.Names["en"]
	info.ContinentCode = strings.ToUpper(rec.Continent.Code)
	info.City = rec.City.Names["en"]

	if len(rec.Subdivisions) > 0 {
		info.Region = rec.Subdivisions[0].Names["en"]
		info.RegionCode = strings.ToUpper(rec.Subdivisions[0].ISOCode)
	}

	info.PostalCode = rec.Postal.Code
	info.Latitude = rec.Location.Latitude
	info.Longitude = rec.Location.Longitude
	info.TimeZone = rec.Location.TimeZone
	// info.AccuracyRadius = rec.Location.AccuracyRadius

	return info.CountryCode, nil
}

// FetchGeoIPData 从指定的 URL 获取地理位置信息
func (c *Client) FetchGeoIPData(url string) (IPData, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6000*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		slog.Debug(fmt.Sprintf("创建请求失败: %s, err: %v", url, err))
		return IPData{}, err
	}
	for k, v := range apiCommonHeaders() {
		req.Header.Set(k, v)
	}
	if strings.Contains(url, "checkip.info") {
		req.Header.Set("User-Agent", "PostmanRuntime/7.32.3")
		req.Header.Set("Accept", "*/*")
	}

	if strings.Contains(url, "122911.xyz") {
		req.Header.Set("User-Agent", "subs-check (https://github.com/beck-8/subs-check)")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		slog.Debug(fmt.Sprintf("请求失败: %s, err: %v", url, err))
		return IPData{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		slog.Debug(fmt.Sprintf("请求状态码错误: %s, status: %d", url, resp.StatusCode))
		return IPData{}, fmt.Errorf("status code: %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Debug(fmt.Sprintf("读取响应失败: %s, err: %v", url, err))
		return IPData{}, err
	}

	// 在返回数据中查找 IP 和 国家代码,兼容不同格式的返回数据
	ip, countryCode := ExtractGeoIPStrings(bodyBytes)

	var ipv4, ipv6 string
	if parsed := net.ParseIP(ip); parsed != nil {
		if strings.Contains(ip, ":") {
			ipv6 = ip
		} else {
			ipv4 = ip
		}
	}

	info := IPData{
		IPv4:        ipv4,
		IPv6:        ipv6,
		CountryCode: strings.ToUpper(countryCode),
	}
	c.CheckCDN(&info)

	if info.CountryCode == "CN" {
		slog.Debug("GeoAPI 返回已配置排除的 CN 地区", "host", APIHost(url))
	}
	return info, nil
}

// CheckCDN 检查 IP 是否属于 Cloudflare CDN IP 范围
func (c *Client) CheckCDN(info *IPData) bool {
	cfCdnIPRanges := data.GetCfCdnIPRanges()
	check := func(ipStr string, nets []*net.IPNet) bool {
		if ipStr == "" {
			return false
		}
		parsed := net.ParseIP(ipStr)
		if parsed == nil {
			return false
		}
		for _, n := range nets {
			if n != nil && n.Contains(parsed) {
				slog.Debug(fmt.Sprintf("IP %s 属于 Cloudflare CDN IP范围: %s", ipStr, n.String()))
				return true
			}
		}
		return false
	}
	if check(info.IPv4, cfCdnIPRanges["ipv4"]) || check(info.IPv6, cfCdnIPRanges["ipv6"]) {
		info.IsCDN = true
		return true
	}
	info.IsCDN = false
	return false
}
