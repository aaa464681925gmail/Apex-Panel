package model

import (
	"time"
)

// RealmRule Realm 端口转发规则（转发管理功能自研实现，不依赖 Pro 授权）
// Protocol: tcp=纯TCP，udp=纯UDP，both=双栈（TCP+UDP，默认）
// Transport: plain=直连，ws=WebSocket，tls=TLS，wss=WebSocket+TLS
// 双端隧道时，监听端与远端须用同一传输方式与参数，否则无法解密。
// SNI: tls/wss 的域名（监听端作 servername，远端作 sni）
// WSHost/WSPath: ws/wss 的 Host 头与路径
// Insecure: 远端 TLS 跳过证书校验（落地端自签证书时需要）
type RealmRule struct {
	ID         int       `json:"ID" gorm:"primaryKey;autoIncrement"`
	Remark     string    `json:"remark" form:"remark"`
	ListenIP   string    `json:"listenIp" form:"listenIp"`
	ListenPort int       `json:"listenPort" form:"listenPort"`
	RemoteHost string    `json:"remoteHost" form:"remoteHost"`
	RemotePort int       `json:"remotePort" form:"remotePort"`
	Protocol   string    `json:"protocol" form:"protocol"`
	Transport  string    `json:"transport" form:"transport"`
	SNI        string    `json:"sni" form:"sni"`
	WSHost     string    `json:"wsHost" form:"wsHost"`
	WSPath     string    `json:"wsPath" form:"wsPath"`
	Insecure   bool      `json:"insecure" form:"insecure"`
	Enable     bool      `json:"enable" form:"enable"`
	NodeLink   string    `json:"nodeLink" form:"nodeLink"`
	CreatedAt  time.Time `json:"CreatedAt"`
	UpdatedAt  time.Time `json:"UpdatedAt"`
}
