package model

import (
	"fmt"

	"x-ui/util/json_util"
	"x-ui/xray"
)

type Protocol string

const (
	VMESS       Protocol = "vmess"
	VLESS       Protocol = "vless"
	Tunnel      Protocol = "tunnel"
	HTTP        Protocol = "http"
	Trojan      Protocol = "trojan"
	Shadowsocks Protocol = "shadowsocks"
	Socks       Protocol = "socks"
	WireGuard   Protocol = "wireguard"
	// Hysteria is the Xray-core inbound protocol string for Hysteria2.
	// Xray-core (pinned v1.260327.0) registers only "hysteria" in
	// infra/conf/xray.go; "hysteria2" is not a valid Xray protocol string,
	// so the panel must store hysteria2 inbounds as "hysteria" with
	// settings.version = 2 (same convention as upstream 3x-ui).
	Hysteria Protocol = "hysteria"
)

type User struct {
	Id       int    `json:"id" gorm:"primaryKey;autoIncrement"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type Inbound struct {
	Id         int    `json:"id" form:"id" gorm:"primaryKey"`
	UserId     int    `json:"-"`
	Up         int64  `json:"up" form:"up"`
	Down       int64  `json:"down" form:"down"`
	Total      int64  `json:"total" form:"total"`
	AllTime    int64  `json:"allTime" form:"allTime" gorm:"default:0"`
	Remark     string `json:"remark" form:"remark"`
	Enable     bool   `json:"enable" form:"enable"`
	ExpiryTime int64  `json:"expiryTime" form:"expiryTime"`

	// 中文注释: 新增设备限制字段，用于存储每个入站的设备数限制。
	// gorm:"column:device_limit;default:0" 定义了数据库中的字段名和默认值。
	DeviceLimit int `json:"deviceLimit" form:"deviceLimit" gorm:"column:device_limit;default:0"`

	// v12-rev: per-inbound daily auto-reset (Beijing 00:00). Default OFF;
	// existing inbounds have 0/empty, so upgrade changes no behaviour.
	// UpdateInbound copies fields explicitly onto oldInbound and never
	// touches these, so editing an inbound cannot wipe the toggle.
	DailyReset         bool   `json:"dailyReset" form:"dailyReset" gorm:"default:0"`
	DailyResetLastDate string `json:"dailyResetLastDate" form:"dailyResetLastDate" gorm:"column:daily_reset_last_date"`

	ClientStats []xray.ClientTraffic `gorm:"foreignKey:InboundId;references:Id" json:"clientStats" form:"clientStats"`

	// config part
	Listen         string   `json:"listen" form:"listen"`
	Port           int      `json:"port" form:"port"`
	Protocol       Protocol `json:"protocol" form:"protocol"`
	Settings       string   `json:"settings" form:"settings"`
	StreamSettings string   `json:"streamSettings" form:"streamSettings"`
	Tag            string   `json:"tag" form:"tag" gorm:"unique"`
	Sniffing       string   `json:"sniffing" form:"sniffing"`
}

type OutboundTraffics struct {
	Id    int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Tag   string `json:"tag" form:"tag" gorm:"unique"`
	Up    int64  `json:"up" form:"up" gorm:"default:0"`
	Down  int64  `json:"down" form:"down" gorm:"default:0"`
	Total int64  `json:"total" form:"total" gorm:"default:0"`
}

type InboundClientIps struct {
	Id          int    `json:"id" gorm:"primaryKey;autoIncrement"`
	ClientEmail string `json:"clientEmail" form:"clientEmail" gorm:"unique"`
	Ips         string `json:"ips" form:"ips"`
}

type HistoryOfSeeders struct {
	Id         int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SeederName string `json:"seederName"`
}

func (i *Inbound) GenXrayInboundConfig() *xray.InboundConfig {
	listen := i.Listen
	if listen != "" {
		listen = fmt.Sprintf("\"%v\"", listen)
	}
	// 方案3：发给 xray 的客户端邮箱按（入站 id）加后缀（见 xray.XrayEmail），
	// xray 统计按（入站，邮箱）分开，同步不再猜归属。库里仍存原邮箱；
	// 解析失败时原样返回（老行为），不阻塞入站下发。
	settings := json_util.RawMessage(i.Settings)
	if suffixed, err := xray.SuffixSettingsEmails(i.Id, i.Settings); err == nil {
		settings = json_util.RawMessage(suffixed)
	}
	return &xray.InboundConfig{
		Listen:         json_util.RawMessage(listen),
		Port:           i.Port,
		Protocol:       string(i.Protocol),
		Settings:       settings,
		StreamSettings: json_util.RawMessage(i.StreamSettings),
		Tag:            i.Tag,
		Sniffing:       json_util.RawMessage(i.Sniffing),
	}
}

type Setting struct {
	Id    int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Key   string `json:"key" form:"key"`
	Value string `json:"value" form:"value"`
}

type Client struct {
	ID       string `json:"id"`
	Security string `json:"security"`
	Password string `json:"password"`
	// Auth is the Hysteria password. Xray-core's hysteria server validates
	// clients by settings.clients[].auth (proxy/hysteria account.Account),
	// not by id, so hysteria clients carry auth instead of a UUID.
	Auth string `json:"auth,omitempty"`

	// 中文注释: 新增“限速”字段，单位 KB/s，0 表示不限速。
	SpeedLimit int `json:"speedLimit" form:"speedLimit"`
	// 中文注释: 超量限速开关，true=超量后限速不断连，false=超量后直接断网次日恢复。
	// 注意：不要加 omitempty，false 必须显式写进 JSON，否则 client-guard 会按默认开处理。
	QuotaThrottle bool `json:"quotaThrottle" form:"quotaThrottle"`
	// 中文注释: 超量限速值，单位 KB/s，0 表示用 client-guard 默认 1024。
	QuotaSpeed int `json:"quotaSpeed" form:"quotaSpeed"`
	// 中文注释: 流量倍率，计费按实际流量 × 倍率扣；默认 1（不填即 1），允许小数如 0.5/2。
	// 注意：0 或负数按 1 处理；只影响设置之后新产生的流量，不追溯改历史累计。
	TrafficMultiplier float64 `json:"trafficMultiplier" form:"trafficMultiplier"`

	Flow       string `json:"flow"`
	Email      string `json:"email"`
	LimitIP    int    `json:"limitIp"`
	TotalGB    int64  `json:"totalGB" form:"totalGB"`
	ExpiryTime int64  `json:"expiryTime" form:"expiryTime"`
	Enable     bool   `json:"enable" form:"enable"`
	TgID       int64  `json:"tgId" form:"tgId"`
	SubID      string `json:"subId" form:"subId"`
	Comment    string `json:"comment" form:"comment"`
	Reset      int    `json:"reset" form:"reset"`
	CreatedAt  int64  `json:"created_at,omitempty"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
}

type VLESSSettings struct {
	Clients    []Client `json:"clients"`
	Decryption string   `json:"decryption"`
	Encryption string   `json:"encryption"`
	Fallbacks  []any    `json:"fallbacks"`
}
