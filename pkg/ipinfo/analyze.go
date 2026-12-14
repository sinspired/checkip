package ipinfo

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
)

// GetAnalyzed 获取出口 IP 地址和地理位置信息并分析 CDN 信息, 收到 ctx 取消信号时，会加速进行获取;
// countryCode_tag examples:
//
// - BadCFNode: HK⁻¹
//
// - CFNodeWithSameCountry: HK¹⁺
//
// - CFNodeWithDifferentCountry: HK¹-US⁰
//
// - NodeWithoutCF: HK²
//
// - 前两位字母是实际浏览网站识别的位置, -US⁰为使用CF CDN服务的网站识别的位置, 比如GPT, X等
func (c *Client) GetAnalyzed(ctx context.Context, cfLoc string, cfIP string) (loc, ip, countryCodeTag, ispTag string, err error) {
	loc, ip, countryCodeTag, ispTag, _, err = c.GetAnalyzedDetailed(ctx, cfLoc, cfIP)
	if err != nil {
		return "", "", "", "", err
	}
	return loc, ip, countryCodeTag, ispTag, nil
}

// GetAnalyzedDetailed 获取出口 IP 地址和地理位置信息并分析 CDN 信息, 收到 ctx 取消信号时，会加速进行获取;除原有检测结果外，还返回 IP API、GeoIP 阶段、MaxMind、Cloudflare Trace 和 ISP 来源。
// countryCode_tag examples:
//
// - BadCFNode: HK⁻¹
//
// - CFNodeWithSameCountry: HK¹⁺
//
// - CFNodeWithDifferentCountry: HK¹-US⁰
//
// - NodeWithoutCF: HK²
//
// - 前两位字母是实际浏览网站识别的位置, -US⁰为使用CF CDN服务的网站识别的位置, 比如GPT, X等
func (c *Client) GetAnalyzedDetailed(ctx context.Context, cfLoc string, cfIP string) (loc, ip, countryCodeTag, ispTag string, diag GeoIPDiagnostics, err error) {
	ipData, diag, err := c.GetGeoIPDataDetailed(ctx)
	if cfLoc != "" {
		diag.CFTraceRegion = strings.ToUpper(strings.TrimSpace(cfLoc))
	}
	if cfIP != "" {
		diag.CFTraceIP = strings.TrimSpace(cfIP)
	}
	if err != nil {
		// 即使没有国家码，也把已成功提取的出口 IP 留给调用方做 ISP API 兜底。
		return "", diag.IP, "", "", diag, fmt.Errorf("failed to get IP info data: %w", err)
	}

	ip = firstIP(ipData)
	diag.IP = ip
	diag.IsCDN = ipData.IsCDN

	// CN 不判断 Cloudflare 代理。
	if ipData.CountryCode == "CN" {
		return ipData.ContinentCode, ip, "Local ISP", "", diag, nil
	}

	// 实际ip的isp标签
	slog.Debug("GetAnalyzed", "ip", ip, "isCDN", ipData.IsCDN, "countryCode", ipData.CountryCode, "cfLoc", cfLoc, "cfIP", cfIP)
	ispTag, ispInfo, ispAttempts := c.GetISPInfoDetailedWithAttempts(ip)
	diag.ISPAPIAttempts = appendUniqueISPAttempts(diag.ISPAPIAttempts, ispAttempts...)
	if ispInfo != nil {
		diag.ISPSource = ispInfo.Source
		diag.ISPCountry = strings.ToUpper(ispInfo.CountryCode)
		diag.ISPType = string(ispInfo.Type)
		if ip == "" && ispInfo.IP != "" {
			ip = ispInfo.IP
			ispIPData := CreateIPDataFromIP(ip)
			ipData.IPv4, ipData.IPv6 = ispIPData.IPv4, ispIPData.IPv6
			c.CheckCDN(&ipData)
			diag.IP = ip
			diag.IsCDN = ipData.IsCDN
		}
	}

	if !ipData.IsCDN {
		countryCodeTag = ipData.CountryCode + "²"
		return ipData.CountryCode, ip, countryCodeTag, ispTag, diag, nil
	}

	cfProxyInfo := c.GetCfProxyInfo(&ipData, cfLoc, cfIP)
	diag.CFTraceRegion = strings.ToUpper(cfProxyInfo.cfLoc)
	diag.CFTraceIP = cfProxyInfo.cfIP

	switch {
	case cfProxyInfo.isCFProxy && cfProxyInfo.cfLoc != "" && cfProxyInfo.exitLoc == cfProxyInfo.cfLoc:
		// 相同国家必须先于通用 CF 分支判断，否则原先的 HK¹⁺ 分支永远无法命中。
		cfISPTag, _, cfISPAttempts := c.GetISPInfoDetailedWithAttempts(cfProxyInfo.cfIP)
		diag.ISPAPIAttempts = appendUniqueISPAttempts(diag.ISPAPIAttempts, cfISPAttempts...)
		ispTag = mergeISPTag(ispTag, cfISPTag)
		countryCodeTag = cfProxyInfo.exitLoc + "¹⁺"

	case cfProxyInfo.isCFProxy && cfProxyInfo.cfLoc != "":
		cfISPTag, _, cfISPAttempts := c.GetISPInfoDetailedWithAttempts(cfProxyInfo.cfIP)
		diag.ISPAPIAttempts = appendUniqueISPAttempts(diag.ISPAPIAttempts, cfISPAttempts...)
		ispTag = mergeISPTag(ispTag, cfISPTag)
		countryCodeTag = formatCountryTag(cfProxyInfo.exitLoc, cfProxyInfo.cfLoc)

	case cfProxyInfo.isCFProxy && cfProxyInfo.cfLoc == "":
		if !c.CheckCloudflareQuick() {
			countryCodeTag = cfProxyInfo.exitLoc + "⁻¹"
		} else {
			ispTagCF, countryCodeCF, cfISPAttempts := c.GetISPInfoCFfallbackDetailed()
			diag.ISPAPIAttempts = appendUniqueISPAttempts(diag.ISPAPIAttempts, cfISPAttempts...)
			ispTag = mergeISPTag(ispTag, ispTagCF)
			countryCodeTag = formatCountryTag(cfProxyInfo.exitLoc, countryCodeCF)
		}

	case cfProxyInfo.isCFProxy:
		countryCodeTag = formatCountryTag(cfProxyInfo.exitLoc, cfProxyInfo.cfLoc)

	default:
		countryCodeTag = cfProxyInfo.exitLoc + "²"
	}

	return cfProxyInfo.exitLoc, ip, countryCodeTag, ispTag, diag, nil
}

// GetCfProxyInfo 获取 /cdn-cgi/trace 获取的 CDN 节点位置
func (c *Client) GetCfProxyInfo(info *IPData, cfLoc string, cfIP string) (cfProxyInfo CFProxyInfo) {
	cfRelayLoc, cfRelayIP := cfLoc, cfIP
	if cfLoc == "" {
		cfRelayLoc, cfRelayIP = c.GetCFTrace()
	}

	cfProxyInfo.isCFProxy = info.IsCDN && (info.IPv4 != cfRelayIP || info.IPv6 != "")

	cfProxyInfo.exitLoc = info.CountryCode
	cfProxyInfo.cfLoc = cfRelayLoc
	cfProxyInfo.cfIP = cfRelayIP
	return cfProxyInfo
}

// 合并 ISP 标签，避免重复角标
func mergeISPTag(base, cf string) string {
	if cf == "" {
		if base != "" {
			return base + "¹[未知]⁰"
		}
		return base
	}
	if base == "" {
		return cf
	}
	if base == cf {
		return base + "¹⁰"
	}
	return base + "¹" + cf + "⁰"
}

// 格式化国家代码标签
func formatCountryTag(exitLoc, cfLoc string) string {
	if exitLoc == "" {
		return cfLoc
	}
	if cfLoc == "" {
		return exitLoc
	}
	return exitLoc + "¹-" + cfLoc + "⁰"
}
