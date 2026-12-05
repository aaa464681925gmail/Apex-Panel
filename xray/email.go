package xray

import (
	"encoding/json"
	"strconv"
	"strings"
)

// 方案3：同名可跨入站——xray 只按邮箱记流量、不记入站，同一邮箱挂在
// 多个入站上时，面板同步无法分清流量归属（bwg 19/20 号入站约 16G 记
// 错）。面板给 xray 的邮箱按（入站 id）加后缀，xray 统计天然按
// （入站，邮箱）分开；面板库里仍存原邮箱，显示、链接、订阅、
// client-guard 一律用原邮箱，只在与 xray 打交道（下发配置、API 加删
// 用户、读统计、access log）时加/剥后缀。
// 格式：原邮箱 + "#" + 入站 id，如 优化线路10#20。
// 注意：所有客户端统一加后缀（不只重名），避免“某邮箱后来进了第二
// 个入站时第一入站的 xray 邮箱要改名、统计断档”的迁移问题。
const EmailInboundSep = "#"

// XrayEmail 返回该客户端在某入站里交给 xray 的邮箱（带入站后缀）。
func XrayEmail(inboundId int, email string) string {
	if email == "" {
		return email
	}
	return email + EmailInboundSep + strconv.Itoa(inboundId)
}

// SplitXrayEmail 解析带后缀的 xray 邮箱。ok=false 表示无有效后缀
// （老数据/原始邮箱），调用方按原有逻辑处理。原邮箱本身含 "#" 时按
// 最后一个 "#" 切分；后缀须为正整数才认。
func SplitXrayEmail(s string) (email string, inboundId int, ok bool) {
	i := strings.LastIndex(s, EmailInboundSep)
	if i <= 0 {
		return s, 0, false
	}
	id, err := strconv.Atoi(s[i+1:])
	if err != nil || id <= 0 {
		return s, 0, false
	}
	return s[:i], id, true
}

// StripXrayEmailSuffix 去掉 xray 邮箱的入站后缀（无后缀时原样返回）。
func StripXrayEmailSuffix(s string) string {
	email, _, ok := SplitXrayEmail(s)
	if !ok {
		return s
	}
	return email
}

// SuffixSettingsEmails 把入站 settings JSON 里 clients[].email 逐个按
// （入站 id）加后缀，供发给 xray 的配置使用。解析失败时返回原串与 error
// （调用方原样返回、不阻塞入站下发）。
func SuffixSettingsEmails(inboundId int, settingsJSON string) (string, error) {
	var settings map[string]any
	if err := json.Unmarshal([]byte(settingsJSON), &settings); err != nil {
		return settingsJSON, err
	}
	clients, ok := settings["clients"].([]any)
	if !ok {
		return settingsJSON, nil
	}
	for _, c := range clients {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if em, _ := cm["email"].(string); em != "" {
			cm["email"] = XrayEmail(inboundId, em)
		}
	}
	out, err := json.Marshal(settings)
	if err != nil {
		return settingsJSON, err
	}
	return string(out), nil
}
