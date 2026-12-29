package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"golang.org/x/crypto/curve25519"

	"x-ui/config"
	"x-ui/database"
	"x-ui/database/model"
	"x-ui/util/common"

	"gorm.io/gorm"
)

// RealmService Realm 端口转发管理业务逻辑
// 说明：本功能为自研实现，对标 realm-xwPF 的转发部分（只做转发，不做流量狗），
// 不调用、不绕过 Pro 授权校验与 Buy_ShouQuan_Bot 相关代码。
// 不做：流量统计、限速、配额、到期阻断、Telegram/webhook 通知、nftables。
type RealmService struct{}

// Realm 二进制与配置路径（跟随面板的 bin 目录，与 xray 同目录）
// 注意：config.GetBinFolderPath() 在未设 XUI_BIN_FOLDER 时返回相对路径 "bin"，
// 面板自身的文件操作靠进程工作目录解析，systemd 单元则必须用绝对路径，
// 所以单元文件与日志路径用 realmBinDirAbs()。
func realmBinPath() string    { return filepath.Join(config.GetBinFolderPath(), "realm") }
func realmConfigPath() string { return filepath.Join(config.GetBinFolderPath(), "realm.json") }
func realmLogPath() string    { return filepath.Join(config.GetBinFolderPath(), "realm.log") }

// realmBinDirAbs realm 的 bin 目录绝对路径
func realmBinDirAbs() string {
	p := config.GetBinFolderPath()
	if filepath.IsAbs(p) {
		return p
	}
	// 中文注释：面板二进制在 /usr/local/x-ui/x-ui，bin 目录在其同级；
	// 开发环境（go run / go-build）下退回进程工作目录解析
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		lower := strings.ToLower(filepath.ToSlash(exeDir))
		if !strings.Contains(lower, "/go-build") && !strings.Contains(lower, "/appdata/local/temp/") {
			return filepath.Join(exeDir, p)
		}
	}
	if wd, err := os.Getwd(); err == nil {
		return filepath.Join(wd, p)
	}
	return p
}

func realmBinPathAbs() string    { return filepath.Join(realmBinDirAbs(), "realm") }
func realmConfigPathAbs() string { return filepath.Join(realmBinDirAbs(), "realm.json") }
func realmLogPathAbs() string    { return filepath.Join(realmBinDirAbs(), "realm.log") }

const realmServiceUnit = "/etc/systemd/system/realm.service"
const realmGithubRepo = "zhboner/realm"

// realmReleaseTag GitHub API 返回的最新 release（仅取 tag_name）
type realmReleaseTag struct {
	TagName string `json:"tag_name"`
}

// =================================================================
// 状态与规则 CRUD
// =================================================================

// GetStatus 返回 realm 安装与运行状态 + 规则统计
func (s *RealmService) GetStatus() (map[string]any, error) {
	installed := s.IsInstalled()
	status := map[string]any{
		"installed":    installed,
		"running":      false,
		"version":      "",
		"ruleCount":    0,
		"enabledCount": 0,
	}
	if installed {
		status["version"] = s.GetVersion()
		status["running"] = s.IsRunning()
	}
	db := database.GetDB()
	var total, enabled int64
	_ = db.Model(model.RealmRule{}).Count(&total).Error
	_ = db.Model(model.RealmRule{}).Where("enable = ?", true).Count(&enabled).Error
	// 规则数按实际显示的合并列表计（托管+未托管），不是只数库——
	// 只数库时，未托管规则再多也显示 0 条（bwg 4 条全是未托管）
	if display, err := s.ListRulesDisplay(); err == nil {
		total = int64(len(display))
		enabled = 0
		for _, d := range display {
			if en, _ := d["enable"].(bool); en {
				enabled++
			}
		}
	}
	status["ruleCount"] = total
	status["enabledCount"] = enabled
	return status, nil
}

// ListRules 返回全部转发规则（按监听端口排序）
func (s *RealmService) ListRules() ([]*model.RealmRule, error) {
	db := database.GetDB()
	var rules []*model.RealmRule
	if err := db.Model(model.RealmRule{}).Order("listen_port ASC").Find(&rules).Error; err != nil {
		return nil, err
	}
	return rules, nil
}

// ListRulesDisplay 规则列表（显示用）：合并面板库里的托管规则与
// 实际配置文件里的未托管规则，未托管的也显示出来（managed=false），
// 否则只在 config.json 里配的转发在面板上永远看不到（bwg 4 条全是未托管）。
// 规则本身一根不动，只读。
func (s *RealmService) ListRulesDisplay() ([]map[string]any, error) {
	dbRules, err := s.ListRules()
	if err != nil {
		return nil, err
	}
	display := []map[string]any{}
	matched := map[string]bool{}
	for _, r := range dbRules {
		display = append(display, map[string]any{
			"ID": r.ID, "remark": r.Remark,
			"listenIp": r.ListenIP, "listenPort": r.ListenPort,
			"remoteHost": r.RemoteHost, "remotePort": r.RemotePort,
			"protocol": r.Protocol, "transport": r.Transport,
			"sni": r.SNI, "wsHost": r.WSHost, "wsPath": r.WSPath, "insecure": r.Insecure,
			"enable": r.Enable, "nodeLink": r.NodeLink,
			"managed": true,
			"listen":  net.JoinHostPort(r.ListenIP, fmt.Sprintf("%d", r.ListenPort)),
			"remote":  net.JoinHostPort(r.RemoteHost, fmt.Sprintf("%d", r.RemotePort)),
		})
		matched[realmRuleKey(r.ListenIP, r.ListenPort, r.RemoteHost, r.RemotePort)] = true
	}
	// 再把配置文件里有、库里没有的未托管规则补进来
	if cfg, err := loadActiveRealmConfig(); err == nil && cfg != nil {
		for _, ep := range cfg.Endpoints {
			lh, lpStr, lerr := net.SplitHostPort(ep.Listen)
			rh, rpStr, rerr := net.SplitHostPort(ep.Remote)
			if lerr != nil || rerr != nil {
				continue
			}
			lp, rport := 0, 0
			fmt.Sscanf(lpStr, "%d", &lp)
			fmt.Sscanf(rpStr, "%d", &rport)
			key := realmRuleKey(lh, lp, rh, rport)
			if matched[key] {
				continue
			}
			matched[key] = true
			proto := "both"
			if noTCP, ok := ep.Network["no_tcp"].(bool); ok && noTCP {
				proto = "udp"
			} else if useUDP, ok := ep.Network["use_udp"].(bool); ok && !useUDP {
				proto = "tcp"
			}
			display = append(display, map[string]any{
				"ID": 0, "remark": "",
				"listenIp": strings.Trim(lh, "[]"), "listenPort": lp,
				"remoteHost": strings.Trim(rh, "[]"), "remotePort": rport,
				"protocol": proto, "transport": "plain",
				"sni": "", "wsHost": "", "wsPath": "", "insecure": false,
				"enable": true, "nodeLink": ep.NodeLink,
				"managed": false,
				"listen":  ep.Listen, "remote": ep.Remote,
			})
		}
	}
	sort.Slice(display, func(i, j int) bool {
		pi, _ := display[i]["listenPort"].(int)
		pj, _ := display[j]["listenPort"].(int)
		return pi < pj
	})
	return display, nil
}

// realmRuleKey 规则匹配键（监听+远端，host 归一化去括号小写）
func realmRuleKey(listenHost string, listenPort int, remoteHost string, remotePort int) string {
	norm := func(h string) string { return strings.ToLower(strings.Trim(h, "[]")) }
	return fmt.Sprintf("%s:%d>%s:%d", norm(listenHost), listenPort, norm(remoteHost), remotePort)
}

// loadActiveRealmConfig 读当前服务实际在用的 realm 配置文件
func loadActiveRealmConfig() (*realmConfigFile, error) {
	cfgPath := activeRealmConfigPath()
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	var cfg realmConfigFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// GetRule 按 ID 取一条规则
func (s *RealmService) GetRule(id int) (*model.RealmRule, error) {
	db := database.GetDB()
	rule := &model.RealmRule{}
	if err := db.Model(model.RealmRule{}).First(rule, id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, common.NewError("规则不存在")
		}
		return nil, err
	}
	return rule, nil
}

// AddRule 新增一条转发规则，保存后重载 realm 配置
func (s *RealmService) AddRule(rule *model.RealmRule) error {
	// keep caller enable
	if err := validateRealmRule(rule, 0); err != nil {
		return err
	}
	if err := database.GetDB().Create(rule).Error; err != nil {
		return err
	}
	return s.reloadRealm()
}

// UpdateRule 修改一条转发规则，保存后重载 realm 配置
func (s *RealmService) UpdateRule(rule *model.RealmRule) error {
	if rule.ID == 0 {
		return common.NewError("缺少规则 ID")
	}
	if _, err := s.GetRule(rule.ID); err != nil {
		return err
	}
	if err := validateRealmRule(rule, rule.ID); err != nil {
		return err
	}
	rule.UpdatedAt = time.Now()
	if err := database.GetDB().Model(model.RealmRule{}).Where("id = ?", rule.ID).Updates(map[string]any{
		"remark":      rule.Remark,
		"listen_ip":   rule.ListenIP,
		"listen_port": rule.ListenPort,
		"remote_host": rule.RemoteHost,
		"remote_port": rule.RemotePort,
		"protocol":    rule.Protocol,
		"transport":   rule.Transport,
		"sni":         rule.SNI,
		"ws_host":     rule.WSHost,
		"ws_path":     rule.WSPath,
		"insecure":    rule.Insecure,
		"enable":      rule.Enable,
		"node_link":   rule.NodeLink,
		"updated_at":  rule.UpdatedAt,
	}).Error; err != nil {
		return err
	}
	return s.reloadRealm()
}

// DeleteRule 删除一条转发规则，删除后重载 realm 配置
func (s *RealmService) DeleteRule(id int) error {
	if _, err := s.GetRule(id); err != nil {
		return err
	}
	if err := database.GetDB().Delete(model.RealmRule{}, id).Error; err != nil {
		return err
	}
	return s.reloadRealm()
}

// AdoptRule 收编一条未托管规则：按表单值先导入库（变托管），再按面板
// 正常流程重写配置并重启；原监听的旧端点一并从配置里去掉，避免改监听
// 后旧端点残留造成重复转发。
func (s *RealmService) AdoptRule(oldListen string, rule *model.RealmRule) error {
	rule.ID = 0
	// keep caller enable
	if err := validateRealmRule(rule, 0); err != nil {
		return err
	}
	// 新监听端口不得与现配置里其它端点冲突（库校验只查库，查不到未托管的）
	if existing, err := loadActiveRealmConfig(); err == nil && existing != nil {
		want := normalizeRealmListen(net.JoinHostPort(rule.ListenIP, fmt.Sprintf("%d", rule.ListenPort)))
		for _, ep := range existing.Endpoints {
			if normalizeRealmListen(ep.Listen) == normalizeRealmListen(oldListen) {
				continue
			}
			if normalizeRealmListen(ep.Listen) == want {
				return common.NewError(fmt.Sprintf("监听端口 %d 已被其他规则占用", rule.ListenPort))
			}
		}
	}
	if err := database.GetDB().Create(rule).Error; err != nil {
		return err
	}
	return s.reloadRealmExcluding(oldListen)
}

// DeleteUnmanagedRule 删除一条未托管规则：从配置文件里删掉该监听的端点
// 并重写配置、重启 Realm；库里若有对应行也一并删。其它端点一根不动。
func (s *RealmService) DeleteUnmanagedRule(listen string) error {
	listen = strings.TrimSpace(listen)
	if listen == "" {
		return common.NewError("缺少监听地址")
	}
	existing, err := loadActiveRealmConfig()
	if err != nil || existing == nil {
		return common.NewError("规则不存在")
	}
	found := false
	for _, ep := range existing.Endpoints {
		if normalizeRealmListen(ep.Listen) == normalizeRealmListen(listen) {
			found = true
			break
		}
	}
	if !found {
		return common.NewError("规则不存在")
	}
	// 库里若有对应行也一并删（按监听 IP+端口匹配）
	if lh, lpStr, lerr := net.SplitHostPort(listen); lerr == nil {
		lp := 0
		fmt.Sscanf(lpStr, "%d", &lp)
		_ = database.GetDB().Where("listen_ip = ? AND listen_port = ?", strings.Trim(lh, "[]"), lp).Delete(model.RealmRule{}).Error
	}
	return s.reloadRealmExcluding(listen)
}

// ToggleRule 启用/禁用一条规则，变更后重载 realm 配置
func (s *RealmService) ToggleRule(id int, enable bool) error {
	if _, err := s.GetRule(id); err != nil {
		return err
	}
	if err := database.GetDB().Model(model.RealmRule{}).Where("id = ?", id).Updates(map[string]any{
		"enable":     enable,
		"updated_at": time.Now(),
	}).Error; err != nil {
		return err
	}
	return s.reloadRealm()
}

// =================================================================
// 规则校验
// =================================================================

// validateRealmRule 校验规则字段；excludeID>0 时监听端口冲突检查跳过该 ID（修改时用）
func validateRealmRule(rule *model.RealmRule, excludeID int) error {
	// 中文注释：默认值补齐
	rule.ListenIP = strings.TrimSpace(rule.ListenIP)
	rule.RemoteHost = strings.TrimSpace(rule.RemoteHost)
	rule.Protocol = strings.TrimSpace(rule.Protocol)
	rule.Transport = strings.TrimSpace(rule.Transport)
	rule.SNI = strings.TrimSpace(rule.SNI)
	rule.WSHost = strings.TrimSpace(rule.WSHost)
	rule.WSPath = strings.TrimSpace(rule.WSPath)
	rule.Remark = strings.TrimSpace(rule.Remark)
	if rule.ListenIP == "" {
		rule.ListenIP = "0.0.0.0"
	}
	if rule.Protocol == "" {
		rule.Protocol = "both"
	}
	if rule.Transport == "" {
		rule.Transport = "plain"
	}
	if rule.WSPath == "" {
		rule.WSPath = "/"
	}
	if rule.Remark == "" {
		rule.Remark = fmt.Sprintf("%d->%s:%d", rule.ListenPort, rule.RemoteHost, rule.RemotePort)
	}

	// 中文注释：监听 IP 须为合法 IP
	if ip := net.ParseIP(rule.ListenIP); ip == nil {
		return common.NewError("监听 IP 格式错误")
	}
	// 中文注释：端口范围 1-65535
	if rule.ListenPort < 1 || rule.ListenPort > 65535 {
		return common.NewError("监听端口须在 1-65535 之间")
	}
	if rule.RemotePort < 1 || rule.RemotePort > 65535 {
		return common.NewError("目标端口须在 1-65535 之间")
	}
	// 中文注释：目标地址必填，不含协议头与空格
	if rule.RemoteHost == "" {
		return common.NewError("目标地址不能为空")
	}
	if strings.Contains(rule.RemoteHost, "://") || strings.ContainsAny(rule.RemoteHost, " /") {
		return common.NewError("目标地址填 IP 或域名，不要带 http:// 这类协议头")
	}
	// 中文注释：协议只能是 tcp/udp/both
	if rule.Protocol != "tcp" && rule.Protocol != "udp" && rule.Protocol != "both" {
		return common.NewError("协议错误，只能选纯 TCP / 纯 UDP / 双栈")
	}
	// 中文注释：传输方式只能是 plain/ws/tls/wss
	if rule.Transport != "plain" && rule.Transport != "ws" && rule.Transport != "tls" && rule.Transport != "wss" {
		return common.NewError("传输方式错误，只能选直连 / WS / TLS / WSS")
	}
	// 中文注释：tls/wss 必须填 SNI；ws/wss 必须填 WS Host
	if (rule.Transport == "tls" || rule.Transport == "wss") && rule.SNI == "" {
		return common.NewError("TLS/WSS 传输必须填写 SNI 域名")
	}
	if (rule.Transport == "ws" || rule.Transport == "wss") && rule.WSHost == "" {
		return common.NewError("WS/WSS 传输必须填写 WS Host")
	}
	// 中文注释：监听端口冲突检查（同端口只能有一条规则）
	var count int64
	q := database.GetDB().Model(model.RealmRule{}).Where("listen_port = ?", rule.ListenPort)
	if excludeID > 0 {
		q = q.Where("id != ?", excludeID)
	}
	if err := q.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return common.NewError(fmt.Sprintf("监听端口 %d 已被其他规则占用", rule.ListenPort))
	}
	return nil
}

// =================================================================
// realm 配置生成
// =================================================================

// realm 配置未知字段保留：面板不认识的字段（顶层 / log / network /
// 端点各层，如新版 realm 的 dns、端点上的自定义键）读入时存进 Extra，
// 写回时原样带出，避免一次面板写配置把 standalone 手写配置里的字段
// 静默删掉。已知字段仍由结构体字段管理，Extra 里不存已知键。
func realmExtraFields(data []byte, known ...string) map[string]json.RawMessage {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	for _, k := range known {
		delete(raw, k)
	}
	if len(raw) == 0 {
		return nil
	}
	return raw
}

func realmMarshalWithExtra(base []byte, extra map[string]json.RawMessage) ([]byte, error) {
	if len(extra) == 0 {
		return base, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(base, &raw); err != nil {
		return nil, err
	}
	for k, v := range extra {
		if _, exists := raw[k]; !exists {
			raw[k] = v
		}
	}
	return json.Marshal(raw)
}

// realmEndpoint realm 配置里的一条转发端点
type realmEndpoint struct {
	Listen          string         `json:"listen"`
	Remote          string         `json:"remote"`
	Network         map[string]any `json:"network,omitempty"`
	ListenTransport string         `json:"listen_transport,omitempty"`
	RemoteTransport string         `json:"remote_transport,omitempty"`
	// NodeLink 转发目标本身的节点链接（vless:// 等），仅供面板“一键导出转发节点”用；
	// realm 二进制会忽略这个未知字段，不影响转发。
	NodeLink string                     `json:"node_link,omitempty"`
	Extra    map[string]json.RawMessage `json:"-"`
}

func (ep realmEndpoint) MarshalJSON() ([]byte, error) {
	type Alias realmEndpoint
	base, err := json.Marshal((*Alias)(&ep))
	if err != nil {
		return nil, err
	}
	return realmMarshalWithExtra(base, ep.Extra)
}

func (ep *realmEndpoint) UnmarshalJSON(data []byte) error {
	type Alias realmEndpoint
	var alias Alias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	*ep = realmEndpoint(alias)
	ep.Extra = realmExtraFields(data, "listen", "remote", "network", "listen_transport", "remote_transport", "node_link")
	return nil
}

type realmLogConfig struct {
	Level  string                     `json:"level"`
	Output string                     `json:"output"`
	Extra  map[string]json.RawMessage `json:"-"`
}

func (c realmLogConfig) MarshalJSON() ([]byte, error) {
	type Alias realmLogConfig
	base, err := json.Marshal((*Alias)(&c))
	if err != nil {
		return nil, err
	}
	return realmMarshalWithExtra(base, c.Extra)
}

func (c *realmLogConfig) UnmarshalJSON(data []byte) error {
	type Alias realmLogConfig
	var alias Alias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	*c = realmLogConfig(alias)
	c.Extra = realmExtraFields(data, "level", "output")
	return nil
}

type realmNetworkConfig struct {
	NoTCP  bool                       `json:"no_tcp"`
	UseUDP bool                       `json:"use_udp"`
	Extra  map[string]json.RawMessage `json:"-"`
}

func (c realmNetworkConfig) MarshalJSON() ([]byte, error) {
	type Alias realmNetworkConfig
	base, err := json.Marshal((*Alias)(&c))
	if err != nil {
		return nil, err
	}
	return realmMarshalWithExtra(base, c.Extra)
}

func (c *realmNetworkConfig) UnmarshalJSON(data []byte) error {
	type Alias realmNetworkConfig
	var alias Alias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	*c = realmNetworkConfig(alias)
	c.Extra = realmExtraFields(data, "no_tcp", "use_udp")
	return nil
}

// realmConfigFile realm 配置文件完整结构
type realmConfigFile struct {
	Log       realmLogConfig             `json:"log"`
	Network   realmNetworkConfig         `json:"network"`
	Endpoints []realmEndpoint            `json:"endpoints"`
	Extra     map[string]json.RawMessage `json:"-"`
}

func (cfg realmConfigFile) MarshalJSON() ([]byte, error) {
	type Alias realmConfigFile
	base, err := json.Marshal((*Alias)(&cfg))
	if err != nil {
		return nil, err
	}
	return realmMarshalWithExtra(base, cfg.Extra)
}

func (cfg *realmConfigFile) UnmarshalJSON(data []byte) error {
	type Alias realmConfigFile
	var alias Alias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	*cfg = realmConfigFile(alias)
	cfg.Extra = realmExtraFields(data, "log", "network", "endpoints")
	return nil
}

// buildRealmConfig 按已启用规则生成 realm 配置 JSON
func (s *RealmService) buildRealmConfig(rules []*model.RealmRule) (string, error) {
	cfg := realmConfigFile{}
	cfg.Log.Level = "warn"
	cfg.Log.Output = realmLogPathAbs()
	// 中文注释：全局默认双栈开启，单协议规则在端点上用 network 覆盖
	cfg.Network.NoTCP = false
	cfg.Network.UseUDP = true
	cfg.Endpoints = []realmEndpoint{}
	for _, r := range rules {
		if !r.Enable {
			continue
		}
		ep := realmEndpoint{
			Listen: net.JoinHostPort(r.ListenIP, fmt.Sprintf("%d", r.ListenPort)),
			Remote: net.JoinHostPort(r.RemoteHost, fmt.Sprintf("%d", r.RemotePort)),
		}
		// 中文注释：单协议规则在端点上覆盖全局 network
		switch r.Protocol {
		case "tcp":
			ep.Network = map[string]any{"no_tcp": false, "use_udp": false}
		case "udp":
			ep.Network = map[string]any{"no_tcp": true, "use_udp": true}
		}
		// 中文注释：传输方式（双端隧道时监听与远端用同一组参数）
		ep.ListenTransport, ep.RemoteTransport = buildRealmTransport(r)
		// 中文注释：目标节点链接一并写入端点，供“一键导出转发节点”读取
		ep.NodeLink = r.NodeLink
		cfg.Endpoints = append(cfg.Endpoints, ep)
	}
	bs, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", common.NewError("生成 realm 配置失败")
	}
	return string(bs), nil
}

// buildRealmTransport 按规则生成监听端与远端的 transport 字符串
// 格式取自 realm 官方 examples：tls;sni=域名；ws;host=域名;path=/路径；wss 为两者组合
func buildRealmTransport(r *model.RealmRule) (listen, remote string) {
	switch r.Transport {
	case "ws":
		ws := fmt.Sprintf("ws;host=%s;path=%s", r.WSHost, r.WSPath)
		return ws, ws
	case "tls":
		listen = fmt.Sprintf("tls;servername=%s", r.SNI)
		remote = fmt.Sprintf("tls;sni=%s", r.SNI)
		if r.Insecure {
			remote += ";insecure"
		}
		return listen, remote
	case "wss":
		listen = fmt.Sprintf("ws;host=%s;path=%s;tls;servername=%s", r.WSHost, r.WSPath, r.SNI)
		remote = fmt.Sprintf("ws;host=%s;path=%s;tls;sni=%s", r.WSHost, r.WSPath, r.SNI)
		if r.Insecure {
			remote += ";insecure"
		}
		return listen, remote
	default: // plain
		return "", ""
	}
}

// normalizeRealmListen 归一化监听地址（host 小写去括号 + 端口），用于比对
func normalizeRealmListen(listen string) string {
	h, p, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return strings.ToLower(strings.TrimSpace(listen))
	}
	return strings.ToLower(strings.Trim(h, "[]")) + ":" + strings.TrimSpace(p)
}

// realmEndpointKey 端点匹配键（监听+远端，host 归一化）
func realmEndpointKey(ep realmEndpoint) string {
	lh, lp, _ := net.SplitHostPort(ep.Listen)
	rh, rp, _ := net.SplitHostPort(ep.Remote)
	norm := func(h string) string { return strings.ToLower(strings.Trim(h, "[]")) }
	return fmt.Sprintf("%s:%s>%s:%s", norm(lh), strings.TrimSpace(lp), norm(rh), strings.TrimSpace(rp))
}

// dropRealmEndpointByListen 从端点列表里删掉监听地址匹配的那条（归一化比对）
func dropRealmEndpointByListen(eps []realmEndpoint, listen string) []realmEndpoint {
	want := normalizeRealmListen(listen)
	out := eps[:0]
	for _, ep := range eps {
		if normalizeRealmListen(ep.Listen) == want {
			continue
		}
		out = append(out, ep)
	}
	return out
}

// mergeExistingEndpoints 把现配置文件里的未托管端点合并进来：库里已有
// （按监听+远端全键比对，含已禁用规则）的跳过；监听端口与库规则冲突的
// 也跳过（库优先，避免 realm 绑定冲突）；其余原样保留（含 node_link、
// network、transport）。只做合并，不改任何规则数据。
func mergeExistingEndpoints(cfg *realmConfigFile, rules []*model.RealmRule, existing []realmEndpoint) {
	matched := map[string]bool{}
	listenUsed := map[string]bool{}
	for _, r := range rules {
		ep := realmEndpoint{
			Listen: net.JoinHostPort(r.ListenIP, fmt.Sprintf("%d", r.ListenPort)),
			Remote: net.JoinHostPort(r.RemoteHost, fmt.Sprintf("%d", r.RemotePort)),
		}
		matched[realmEndpointKey(ep)] = true
		listenUsed[normalizeRealmListen(ep.Listen)] = true
	}
	for _, ep := range existing {
		if matched[realmEndpointKey(ep)] {
			// 托管端点由库规则重新生成，但现配置里该端点的未知字段
			// 要带到新端点上，否则每次写配置都会把它们删掉。
			if len(ep.Extra) > 0 {
				for i := range cfg.Endpoints {
					if realmEndpointKey(cfg.Endpoints[i]) == realmEndpointKey(ep) && len(cfg.Endpoints[i].Extra) == 0 {
						cfg.Endpoints[i].Extra = ep.Extra
						break
					}
				}
			}
			continue
		}
		if listenUsed[normalizeRealmListen(ep.Listen)] {
			continue
		}
		cfg.Endpoints = append(cfg.Endpoints, ep)
		matched[realmEndpointKey(ep)] = true
		listenUsed[normalizeRealmListen(ep.Listen)] = true
	}
}

// buildMergedRealmConfig 按库规则生成配置，再把现配置文件里的未托管端点
// 合并进来（原样保留）。excludeListen 非空时先删掉该监听的现存端点
// （供“收编未托管规则”与“删除未托管规则”用，避免改监听后旧端点残留）。
func (s *RealmService) buildMergedRealmConfig(rules []*model.RealmRule, excludeListen string) (string, error) {
	text, err := s.buildRealmConfig(rules)
	if err != nil {
		return "", err
	}
	var cfg realmConfigFile
	if err := json.Unmarshal([]byte(text), &cfg); err != nil {
		return "", common.NewError("生成 realm 配置失败")
	}
	if existing, err := loadActiveRealmConfig(); err == nil && existing != nil {
		// 顶层 / log / network 的未知字段原样保留（已知字段以面板生成为准）。
		cfg.Extra = existing.Extra
		cfg.Log.Extra = existing.Log.Extra
		cfg.Network.Extra = existing.Network.Extra
		eps := existing.Endpoints
		if excludeListen != "" {
			eps = dropRealmEndpointByListen(eps, excludeListen)
		}
		mergeExistingEndpoints(&cfg, rules, eps)
	}
	bs, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", common.NewError("生成 realm 配置失败")
	}
	return string(bs), nil
}

// writeRealmConfig 把当前规则写成 realm 配置文件：写入服务实际在用的
// 配置文件（activeRealmConfigPath；standalone 单元装在 /etc/realm 下时
// 就是它，而不是面板 bin 下的 realm.json），并把现配置里未托管的端点
// 原样合并进来，避免一次面板操作清空其它转发。
func (s *RealmService) writeRealmConfig() error {
	return s.writeRealmConfigExcluding("")
}

// writeRealmConfigExcluding 同上，但先删掉现配置里监听地址为
// excludeListen 的端点（收编/删除未托管规则时用）。
func (s *RealmService) writeRealmConfigExcluding(excludeListen string) error {
	rules, err := s.ListRules()
	if err != nil {
		return err
	}
	text, err := s.buildMergedRealmConfig(rules, excludeListen)
	if err != nil {
		return err
	}
	target := activeRealmConfigPath()
	if dir := filepath.Dir(target); dir != "" {
		_ = os.MkdirAll(dir, 0755)
	}
	if err := os.WriteFile(target, []byte(text), 0644); err != nil {
		return common.NewError("写入 realm 配置失败：" + err.Error())
	}
	return nil
}

// reloadRealm 规则变更后重载 realm：重写配置，已安装则重启服务使规则生效
// 注意：realm 没有热重载接口，改配置必须重启；未安装时只写配置，不启动。
func (s *RealmService) reloadRealm() error {
	return s.reloadRealmExcluding("")
}

// reloadRealmExcluding 同上，但重写配置时先删掉指定监听的现存端点。
func (s *RealmService) reloadRealmExcluding(excludeListen string) error {
	if err := s.writeRealmConfigExcluding(excludeListen); err != nil {
		return err
	}
	if !s.IsInstalled() {
		return nil
	}
	// 中文注释：systemctl restart 在服务停止时也会启动它，规则改完即生效
	if err := s.RestartRealm(); err != nil {
		return common.NewError("重启 realm 失败：" + err.Error())
	}
	return nil
}

// GetConfigText 返回当前服务实际在用的 realm 配置文件内容（供前端查看）
func (s *RealmService) GetConfigText() (string, error) {
	bs, err := os.ReadFile(activeRealmConfigPath())
	if err != nil {
		if os.IsNotExist(err) {
			// 中文注释：配置文件还没生成过，按当前规则现算一份
			rules, lerr := s.ListRules()
			if lerr != nil {
				return "", lerr
			}
			return s.buildRealmConfig(rules)
		}
		return "", common.NewError("读取 realm 配置失败：" + err.Error())
	}
	return string(bs), nil
}

// =================================================================
// realm 二进制与 systemd 服务管理
// =================================================================

// realmInstalledBinPath 返回实际存在的 realm 二进制路径：优先当前
// systemd 单元 ExecStart 指向的那个（activeRealmBinPath），其次
// standalone 安装的 /usr/local/bin/realm，最后面板 bin 目录下的。
// 只查面板 bin 会把 standalone 机器误报“未安装”（版本也拿不到、
// 规则重载不重启服务）。都不存在返回 ""。
func realmInstalledBinPath() string {
	seen := map[string]bool{}
	for _, p := range []string{activeRealmBinPath(), "/usr/local/bin/realm", realmBinPathAbs(), realmBinPath()} {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// IsInstalled 检查 realm 二进制是否存在（含 standalone 安装）
func (s *RealmService) IsInstalled() bool {
	return realmInstalledBinPath() != ""
}

// IsRunning 检查 realm 服务是否在运行
func (s *RealmService) IsRunning() bool {
	if !s.IsInstalled() {
		return false
	}
	_, err := realmRunCmd(15*time.Second, "systemctl", "is-active", "--quiet", "realm")
	return err == nil
}

// GetVersion 返回 realm 版本（realm -v），拿不到返回空。
// 对实际在用的二进制跑（standalone 机器上是 /usr/local/bin/realm），
// 不是只对面板 bin 下那个可能不存在的摆设跑。
func (s *RealmService) GetVersion() string {
	binPath := realmInstalledBinPath()
	if binPath == "" {
		return ""
	}
	return realmVersionOf(binPath)
}

// StartRealm 启动 realm 服务
func (s *RealmService) StartRealm() error {
	if !s.IsInstalled() {
		return common.NewError("realm 未安装，请先安装")
	}
	if _, err := realmRunCmd(30*time.Second, "systemctl", "start", "realm"); err != nil {
		return common.NewError("启动 realm 失败：" + err.Error())
	}
	return nil
}

// StopRealm 停止 realm 服务
func (s *RealmService) StopRealm() error {
	if !s.IsInstalled() {
		return common.NewError("realm 未安装")
	}
	if _, err := realmRunCmd(30*time.Second, "systemctl", "stop", "realm"); err != nil {
		return common.NewError("停止 realm 失败：" + err.Error())
	}
	return nil
}

// RestartRealm 重启 realm 服务
func (s *RealmService) RestartRealm() error {
	if !s.IsInstalled() {
		return common.NewError("realm 未安装，请先安装")
	}
	if _, err := realmRunCmd(30*time.Second, "systemctl", "restart", "realm"); err != nil {
		return common.NewError("重启 realm 失败：" + err.Error())
	}
	return nil
}

// realmServiceUnitContent realm 的 systemd 单元文件（异常自动重启，带熔断间隔）
// 注意：systemd 单元里的路径必须是绝对路径，不能用面板的相对 bin 目录。
func realmServiceUnitContent() string {
	return `[Unit]
Description=Realm Port Forwarding Service
Documentation=https://github.com/zhboner/realm
After=network.target
Wants=network.target

[Service]
Restart=always
RestartSec=5s
TimeoutStopSec=20s
Type=simple
WorkingDirectory=` + realmBinDirAbs() + `
ExecStart=` + realmBinPathAbs() + ` -c ` + realmConfigPathAbs() + `

[Install]
WantedBy=multi-user.target
`
}

// InstallRealm 下载官方最新 realm 并安装：二进制 + 配置 + systemd 服务
func (s *RealmService) InstallRealm() (map[string]any, error) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return nil, common.NewError("当前系统不支持 systemd，无法安装 realm 服务")
	}
	tag, err := latestRealmTag()
	if err != nil {
		return nil, err
	}
	asset, err := realmAssetName()
	if err != nil {
		return nil, err
	}
	// 中文注释：下载官方 release 包
	dlURL := fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", realmGithubRepo, tag, asset)
	tmpFile, err := downloadFile(dlURL, 120*time.Second)
	if err != nil {
		return nil, common.NewError("下载 realm 失败：" + err.Error())
	}
	defer os.Remove(tmpFile)
	// 中文注释：解压 tar.gz，包里只有一个 realm 二进制
	binTmp, err := extractRealmBinary(tmpFile)
	if err != nil {
		return nil, common.NewError("解压 realm 失败：" + err.Error())
	}
	defer os.Remove(binTmp)
	// 中文注释：先停掉旧服务（已安装时），再替换二进制
	if s.IsInstalled() {
		_, _ = realmRunCmd(30*time.Second, "systemctl", "stop", "realm")
	}
	if err := os.MkdirAll(config.GetBinFolderPath(), 0755); err != nil {
		return nil, common.NewError("创建目录失败：" + err.Error())
	}
	data, err := os.ReadFile(binTmp)
	if err != nil {
		return nil, common.NewError("读取 realm 二进制失败：" + err.Error())
	}
	if err := os.WriteFile(realmBinPath(), data, 0755); err != nil {
		return nil, common.NewError("安装 realm 二进制失败：" + err.Error())
	}
	// 中文注释：写 systemd 单元并启用
	if err := os.WriteFile(realmServiceUnit, []byte(realmServiceUnitContent()), 0644); err != nil {
		return nil, common.NewError("写入 realm 服务文件失败：" + err.Error())
	}
	if _, err := realmRunCmd(30*time.Second, "systemctl", "daemon-reload"); err != nil {
		return nil, common.NewError("systemctl daemon-reload 失败：" + err.Error())
	}
	if _, err := realmRunCmd(30*time.Second, "systemctl", "enable", "realm"); err != nil {
		return nil, common.NewError("启用 realm 服务失败：" + err.Error())
	}
	// 中文注释：冒烟检查 1：单元文件须能被 systemd 正常加载（相对路径等写法会在这里暴露）
	if loadState, err := realmRunCmd(15*time.Second, "systemctl", "show", "realm", "--property=LoadState"); err != nil || !strings.Contains(loadState, "loaded") {
		return nil, common.NewError("realm 服务单元加载失败，请检查 /etc/systemd/system/realm.service")
	}
	// 中文注释：冒烟检查 2：刚写入的面板二进制须能正常运行（glibc 太老的
	// 系统会在这里暴露）。不能用 GetVersion：它优先查 standalone 二进制，
	// 会把面板二进制跑不起来掩盖掉，而新单元指向的正是面板二进制。
	if ver := realmVersionOf(realmBinPath()); ver == "" {
		return nil, common.NewError("realm 二进制无法运行（可能是系统 glibc 版本太老），请检查 /usr/local/x-ui/bin/realm")
	}
	// 中文注释：按当前规则生成配置；有已启用规则就直接启动
	if err := s.writeRealmConfig(); err != nil {
		return nil, err
	}
	started := false
	enabledCount := int64(0)
	if st, err := s.GetStatus(); err == nil && st != nil {
		// 安全断言：GetStatus 失败时 st 为 nil、或字段类型变化时，
		// 裸 .(int64) 会 panic 把整个安装请求打崩。
		enabledCount, _ = st["enabledCount"].(int64)
	}
	if enabledCount > 0 {
		if err := s.StartRealm(); err != nil {
			return nil, err
		}
		started = true
	}
	return map[string]any{
		"version": tag,
		"started": started,
	}, nil
}

// UninstallRealm 卸载 realm：停服务、取消启用、删除单元/二进制/配置
func (s *RealmService) UninstallRealm() error {
	if !s.IsInstalled() {
		return common.NewError("realm 未安装")
	}
	// IsInstalled 含 standalone 安装，但卸载只删面板自己装的那套
	// （单元+面板 bin 二进制/配置）；standalone 机器上执行会删掉
	// 它的单元却留下 /usr/local/bin/realm 与其配置，转发直接断。
	// 面板二进制不存在时拒绝，standalone 的去留由管理员手动处理。
	if _, err := os.Stat(realmBinPath()); err != nil {
		if _, err := os.Stat(realmBinPathAbs()); err != nil {
			return common.NewError("当前 realm 是 standalone 安装（非面板安装），面板卸载不处理，请手动卸载")
		}
	}
	_, _ = realmRunCmd(30*time.Second, "systemctl", "stop", "realm")
	_, _ = realmRunCmd(30*time.Second, "systemctl", "disable", "realm")
	_ = os.Remove(realmServiceUnit)
	_, _ = realmRunCmd(30*time.Second, "systemctl", "daemon-reload")
	_ = os.Remove(realmBinPath())
	_ = os.Remove(realmConfigPath())
	return nil
}

// UpdateRealm 更新 realm 二进制到 GitHub 最新 release。
// 只替换当前在跑的那个二进制，不动 systemd 单元与配置文件、不动规则数据。
// 注意：有的机器（如 RN）在跑独立版 realm（/usr/local/bin/realm，
// ExecStart 指向它），面板的安装二进制只是摆设；直接调 InstallRealm
// 会重写单元并用库里规则（可能 0 条）生成空配置，毁掉现有的未托管
// 转发。所以这里只换二进制本体：读单元 ExecStart 定在用的二进制，
// 停服务、替换、（之前在跑就）重启，单元与配置原样保留。
func (s *RealmService) UpdateRealm() (map[string]any, error) {
	if !s.IsInstalled() {
		return nil, common.NewError("realm 未安装")
	}
	tag, err := latestRealmTag()
	if err != nil {
		return nil, err
	}
	binPath := activeRealmBinPath()
	current := realmVersionOf(binPath)
	if normalizeRealmVersion(current) == normalizeRealmVersion(tag) {
		return map[string]any{
			"version": normalizeRealmVersion(current),
			"latest":  normalizeRealmVersion(tag),
			"updated": false,
		}, nil
	}
	asset, err := realmAssetName()
	if err != nil {
		return nil, err
	}
	dlURL := fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", realmGithubRepo, tag, asset)
	tmpFile, err := downloadFile(dlURL, 120*time.Second)
	if err != nil {
		return nil, common.NewError("下载 realm 失败：" + err.Error())
	}
	defer os.Remove(tmpFile)
	binTmp, err := extractRealmBinary(tmpFile)
	if err != nil {
		return nil, common.NewError("解压 realm 失败：" + err.Error())
	}
	defer os.Remove(binTmp)
	// 冒烟先行：新二进制在临时位置就跑不起来（glibc 太老等）时，
	// 根本不要停服务、不要动现二进制。
	if ver := realmVersionOf(binTmp); ver == "" {
		return nil, common.NewError("新 realm 二进制无法运行，未替换现有版本")
	}
	data, err := os.ReadFile(binTmp)
	if err != nil {
		return nil, common.NewError("读取 realm 二进制失败：" + err.Error())
	}
	// 备份现二进制（内容+权限），替换后冒烟/启动失败时回滚；
	// 现二进制不存在时 backup 为 nil，回滚即删掉新文件。
	var backup []byte
	backupMode := os.FileMode(0755)
	if st, err := os.Stat(binPath); err == nil && !st.IsDir() {
		backupMode = st.Mode().Perm()
		if b, err := os.ReadFile(binPath); err == nil {
			backup = b
		}
	}
	wasRunning := s.IsRunning()
	// rollback 恢复旧二进制并在更新前服务在跑时把它重新拉起；
	// 返回回滚过程中的错误说明（空串表示回滚干净）。
	rollback := func() string {
		var problems []string
		if backup != nil {
			if err := os.WriteFile(binPath, backup, backupMode); err != nil {
				problems = append(problems, "恢复旧二进制失败："+err.Error())
			}
		} else {
			_ = os.Remove(binPath)
		}
		if wasRunning {
			if _, err := realmRunCmd(30*time.Second, "systemctl", "start", "realm"); err != nil {
				problems = append(problems, "回滚后启动 realm 失败："+err.Error())
			}
		}
		if len(problems) == 0 {
			return ""
		}
		return "（" + strings.Join(problems, "；") + "）"
	}
	if wasRunning {
		_, _ = realmRunCmd(30*time.Second, "systemctl", "stop", "realm")
	}
	if err := os.WriteFile(binPath, data, 0755); err != nil {
		return nil, common.NewError("替换 realm 二进制失败，已回滚旧版本：" + err.Error() + rollback())
	}
	// 冒烟：落盘后的新二进制须能正常运行，失败回滚并恢复运行状态。
	if ver := realmVersionOf(binPath); ver == "" {
		return nil, common.NewError("新 realm 二进制无法运行，已回滚旧版本" + rollback())
	}
	if wasRunning {
		if err := s.StartRealm(); err != nil {
			return nil, common.NewError("新版本启动 realm 失败，已回滚旧版本：" + err.Error() + rollback())
		}
	}
	return map[string]any{
		"version": normalizeRealmVersion(tag),
		"latest":  normalizeRealmVersion(tag),
		"updated": true,
		"started": wasRunning,
	}, nil
}

// activeRealmBinPath 当前 realm 服务实际在用的二进制路径：
// 读 /etc/systemd/system/realm.service 的 ExecStart 第一项；
// 读不到就退回面板自己的二进制路径。
func activeRealmBinPath() string {
	unit, err := os.ReadFile(realmServiceUnit)
	if err == nil {
		for _, line := range strings.Split(string(unit), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "ExecStart=") {
				continue
			}
			rest := strings.TrimSpace(strings.TrimPrefix(line, "ExecStart="))
			if fields := strings.Fields(rest); len(fields) > 0 {
				return fields[0]
			}
		}
	}
	return realmBinPathAbs()
}

// realmVersionOf 对指定二进制跑 -v，取第一行（如 "realm 2.9.6"），跑不起来返回 ""
func realmVersionOf(binPath string) string {
	out, err := realmRunCmd(10*time.Second, binPath, "-v")
	if err != nil {
		return ""
	}
	if line, _, ok := strings.Cut(strings.TrimSpace(out), "\n"); ok {
		return strings.TrimSpace(line)
	}
	return strings.TrimSpace(out)
}

// normalizeRealmVersion 版本号归一化：去掉 "realm "/"Realm " 前缀与 "v" 前缀，
// 只取第一个空白分隔的词（realm -v 会在版本号后跟 [brutal] 等特性标记，
// 如 "Realm 2.9.6 [brutal]..." 与 "v2.9.6" 都归一为 "2.9.6"），方便比较新旧。
func normalizeRealmVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "realm ")
	v = strings.TrimPrefix(v, "Realm ")
	v = strings.TrimPrefix(v, "v")
	if fields := strings.Fields(v); len(fields) > 0 {
		v = fields[0]
	}
	v = strings.TrimPrefix(v, "v")
	return strings.TrimSpace(v)
}

// =================================================================
// 一键导出转发节点
// =================================================================

// activeRealmConfigPath 当前 realm 服务实际在用的配置文件路径：
// 读 /etc/systemd/system/realm.service 的 ExecStart 的 -c 参数；
// 读不到就退回面板自己的配置文件路径。
func activeRealmConfigPath() string {
	unit, err := os.ReadFile(realmServiceUnit)
	if err == nil {
		for _, line := range strings.Split(string(unit), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "ExecStart=") {
				continue
			}
			fields := strings.Fields(strings.TrimPrefix(line, "ExecStart="))
			for i, f := range fields {
				if f == "-c" && i+1 < len(fields) {
					return fields[i+1]
				}
			}
		}
	}
	return realmConfigPathAbs()
}

// outboundIP 本机出口 IP（UDP 拨 8.8.8.8 拿本地地址，不产生真实流量）
func outboundIP() string {
	conn, err := net.DialTimeout("udp", "8.8.8.8:80", 3*time.Second)
	if err != nil {
		return ""
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return addr.IP.String()
	}
	return ""
}

// ExportRealmNodes 一键导出转发节点：以后端实际在用的 realm 配置文件
// 为准，每条带 node_link 的端点，把链接的地址:端口改写成本机 IP +
// 监听端口，其余参数（UUID、SNI、path、pbk 等）原样保留；无 node_link
// 的端点跳过并注明。不改任何规则数据、不重启服务。
func (s *RealmService) ExportRealmNodes() (map[string]any, error) {
	cfgPath := activeRealmConfigPath()
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, common.NewError("读取 realm 配置失败：" + err.Error())
	}
	var cfg realmConfigFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, common.NewError("解析 realm 配置失败：" + err.Error())
	}
	serverIP := outboundIP()
	links := []map[string]any{}
	skipped := []map[string]any{}
	for _, ep := range cfg.Endpoints {
		nodeLink := strings.TrimSpace(ep.NodeLink)
		derived := false
		if nodeLink == "" {
			// 没关联链接时，尝试从本机入站自动推导（目标就是本机入站时）
			remoteHost, remotePortStr, rerr := net.SplitHostPort(ep.Remote)
			remotePort := 0
			if rerr == nil {
				fmt.Sscanf(remotePortStr, "%d", &remotePort)
			}
			if rerr == nil && remotePort > 0 {
				if d, derr := deriveNodeLink(remoteHost, remotePort); derr == nil && d != "" {
					nodeLink = d
					derived = true
				}
			}
			if nodeLink == "" {
				skipped = append(skipped, map[string]any{
					"listen": ep.Listen, "remote": ep.Remote, "reason": "未关联目标节点链接",
				})
				continue
			}
		}
		listenHost, listenPort, err := net.SplitHostPort(ep.Listen)
		if err != nil {
			skipped = append(skipped, map[string]any{
				"listen": ep.Listen, "remote": ep.Remote, "reason": "监听地址格式错误：" + err.Error(),
			})
			continue
		}
		host := strings.Trim(listenHost, "[]")
		if host == "" || host == "0.0.0.0" || host == "::" {
			if serverIP == "" {
				skipped = append(skipped, map[string]any{
					"listen": ep.Listen, "remote": ep.Remote, "reason": "无法获取本机出口 IP",
				})
				continue
			}
			host = serverIP
		}
		newLink, err := rewriteNodeLink(nodeLink, host, listenPort)
		if err != nil {
			skipped = append(skipped, map[string]any{
				"listen": ep.Listen, "remote": ep.Remote, "reason": "链接改写失败：" + err.Error(),
			})
			continue
		}
		links = append(links, map[string]any{
			"listen": ep.Listen, "remote": ep.Remote, "link": newLink, "derived": derived,
		})
	}
	return map[string]any{
		"links":    links,
		"skipped":  skipped,
		"serverIp": serverIP,
		"config":   cfgPath,
	}, nil
}

// rewriteNodeLink 把节点链接的服务器地址与端口改写为 host:port，
// 其余部分（UUID、查询参数、备注等）原样保留。支持 vless/trojan 等
// 标准 URL 形式；vmess（base64 JSON）走 rewriteVmessLink。
func rewriteNodeLink(link, host, port string) (string, error) {
	link = strings.TrimSpace(link)
	u, err := url.Parse(link)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", common.NewError("不是有效的节点链接")
	}
	if u.Scheme == "vmess" {
		return rewriteVmessLink(link, host, port)
	}
	u.Host = net.JoinHostPort(host, port)
	return u.String(), nil
}

// rewriteVmessLink 改写 vmess 链接：base64 解出 JSON，改 add 与 port 再编码回去，
// 编码方式与原链接保持一致（自动识别四种常用 base64 变体）。
func rewriteVmessLink(link, host, port string) (string, error) {
	raw := strings.TrimPrefix(link, "vmess://")
	raw = strings.TrimSpace(raw)
	encs := []*base64.Encoding{
		base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding,
	}
	var payload []byte
	var enc *base64.Encoding
	for _, e := range encs {
		if b, err := e.DecodeString(raw); err == nil {
			payload, enc = b, e
			break
		}
	}
	if enc == nil {
		return "", common.NewError("vmess 链接 base64 解码失败")
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		return "", common.NewError("vmess 链接不是合法 JSON")
	}
	m["add"] = host
	m["port"] = port
	out, err := json.Marshal(m)
	if err != nil {
		return "", common.NewError("vmess 链接编码失败")
	}
	return "vmess://" + enc.EncodeToString(out), nil
}

// ExportRealmNode 导出单条规则的转发节点链接（供行内“复制节点”按钮）。
// 优先用规则关联的 node_link；没有时尝试从本机入站自动推导；
// 都拿不到时返回“未关联目标节点链接”。只读不写，不重启服务。
func (s *RealmService) ExportRealmNode(id int) (map[string]any, error) {
	rule, err := s.GetRule(id)
	if err != nil {
		return nil, err
	}
	link := strings.TrimSpace(rule.NodeLink)
	derived := false
	if link == "" {
		d, err := deriveNodeLink(rule.RemoteHost, rule.RemotePort)
		if err != nil || d == "" {
			return map[string]any{"link": ""}, common.NewError("未关联目标节点链接")
		}
		link = d
		derived = true
	}
	host := strings.Trim(rule.ListenIP, "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = outboundIP()
		if host == "" {
			return nil, common.NewError("无法获取本机出口 IP")
		}
	}
	newLink, err := rewriteNodeLink(link, host, fmt.Sprintf("%d", rule.ListenPort))
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"link":    newLink,
		"listen":  net.JoinHostPort(rule.ListenIP, fmt.Sprintf("%d", rule.ListenPort)),
		"remote":  net.JoinHostPort(rule.RemoteHost, fmt.Sprintf("%d", rule.RemotePort)),
		"derived": derived,
	}, nil
}

// ExportRealmNodeByListen 按监听地址导出一条未托管规则的转发节点链接
// （供行内“复制节点”按钮，未托管规则没有库 ID）。
// 优先用 config 里该端点的 node_link；没有时尝试从本机入站自动推导；
// 都拿不到时返回“未关联目标节点链接”。只读不写，不重启服务。
func (s *RealmService) ExportRealmNodeByListen(listen string) (map[string]any, error) {
	cfg, err := loadActiveRealmConfig()
	if err != nil {
		return nil, common.NewError("读取 realm 配置失败")
	}
	listen = strings.TrimSpace(listen)
	var ep *realmEndpoint
	for i := range cfg.Endpoints {
		if cfg.Endpoints[i].Listen == listen {
			ep = &cfg.Endpoints[i]
			break
		}
		// 归一化再比一次（[::]:31041 与 :::31041 这类写法差异）
		lh, lpStr, lerr := net.SplitHostPort(cfg.Endpoints[i].Listen)
		rh, rpStr, rerr := net.SplitHostPort(listen)
		if lerr == nil && rerr == nil {
			lp, rp := 0, 0
			fmt.Sscanf(lpStr, "%d", &lp)
			fmt.Sscanf(rpStr, "%d", &rp)
			if strings.EqualFold(strings.Trim(lh, "[]"), strings.Trim(rh, "[]")) && lp == rp {
				ep = &cfg.Endpoints[i]
				break
			}
		}
	}
	if ep == nil {
		return nil, common.NewError("规则不存在")
	}
	link := strings.TrimSpace(ep.NodeLink)
	derived := false
	if link == "" {
		remoteHost, remotePortStr, rerr := net.SplitHostPort(ep.Remote)
		remotePort := 0
		if rerr == nil {
			fmt.Sscanf(remotePortStr, "%d", &remotePort)
		}
		if rerr == nil && remotePort > 0 {
			if d, derr := deriveNodeLink(remoteHost, remotePort); derr == nil && d != "" {
				link = d
				derived = true
			}
		}
		if link == "" {
			return map[string]any{"link": ""}, common.NewError("未关联目标节点链接")
		}
	}
	listenHost, listenPort, err := net.SplitHostPort(ep.Listen)
	if err != nil {
		return nil, common.NewError("监听地址格式错误")
	}
	host := strings.Trim(listenHost, "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = outboundIP()
		if host == "" {
			return nil, common.NewError("无法获取本机出口 IP")
		}
	}
	newLink, err := rewriteNodeLink(link, host, listenPort)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"link": newLink, "listen": ep.Listen, "remote": ep.Remote, "derived": derived,
	}, nil
}

// deriveNodeLink 从本机入站自动推导目标节点链接：
// 当转发目标就是本机某个 VLESS 入站（remote 是本机 IP/回环且端口
// 对上本机入站端口）时，直接用该入站的客户端与传输配置拼出
// vless 链接，不用用户再贴。跨机目标推导不了，返回错误。
func deriveNodeLink(remoteHost string, remotePort int) (string, error) {
	remoteHost = strings.TrimSpace(remoteHost)
	if remoteHost == "" {
		return "", common.NewError("目标地址为空")
	}
	if !isLocalHost(remoteHost) {
		return "", common.NewError("目标不在本机")
	}
	var inbound model.Inbound
	db := database.GetDB()
	if err := db.Model(model.Inbound{}).Where("port = ? AND enable = ?", remotePort, true).First(&inbound).Error; err != nil {
		return "", common.NewError("本机没有该端口的入站")
	}
	if string(inbound.Protocol) != "vless" {
		return "", common.NewError("本机该端口不是 VLESS 入站")
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
		return "", common.NewError("入站配置解析失败")
	}
	rawClients, _ := settings["clients"].([]any)
	var client map[string]any
	for _, rc := range rawClients {
		m, ok := rc.(map[string]any)
		if !ok {
			continue
		}
		if en, _ := m["enable"].(bool); en {
			client = m
			break
		}
	}
	if client == nil && len(rawClients) > 0 {
		client, _ = rawClients[0].(map[string]any)
	}
	if client == nil {
		return "", common.NewError("入站没有客户端")
	}
	uuid, _ := client["id"].(string)
	if uuid == "" {
		return "", common.NewError("客户端没有 UUID")
	}
	flow, _ := client["flow"].(string)
	email, _ := client["email"].(string)

	var stream map[string]any
	_ = json.Unmarshal([]byte(inbound.StreamSettings), &stream)
	security, _ := stream["security"].(string)
	network, _ := stream["network"].(string)
	if network == "" {
		network = "tcp"
	}
	q := url.Values{}
	q.Set("encryption", "none")
	q.Set("type", network)
	if security == "reality" {
		rs, _ := stream["realitySettings"].(map[string]any)
		if rs == nil {
			return "", common.NewError("缺少 reality 配置")
		}
		serverNames, _ := rs["serverNames"].([]any)
		sni := ""
		if len(serverNames) > 0 {
			sni, _ = serverNames[0].(string)
		}
		if sni == "" {
			return "", common.NewError("缺少 SNI")
		}
		privKey, _ := rs["privateKey"].(string)
		pbk, err := realityPublicKey(privKey)
		if err != nil {
			return "", common.NewError("推导 pbk 失败")
		}
		shortIds, _ := rs["shortIds"].([]any)
		sid := ""
		if len(shortIds) > 0 {
			sid, _ = shortIds[0].(string)
		}
		// fingerprint 在 realitySettings.settings.fingerprint（客户端侧
		// 设置），不在 realitySettings 顶层；顶层读永远为空、只能退回
		// chrome，用户配的 firefox/safari 等指纹会被改掉。老数据顶层
		// 有值时作回退。
		fp := ""
		if rset, _ := rs["settings"].(map[string]any); rset != nil {
			fp, _ = rset["fingerprint"].(string)
		}
		if fp == "" {
			fp, _ = rs["fingerprint"].(string)
		}
		if fp == "" {
			fp = "chrome"
		}
		q.Set("security", "reality")
		q.Set("sni", sni)
		q.Set("fp", fp)
		q.Set("pbk", pbk)
		if sid != "" {
			q.Set("sid", sid)
		}
	} else if security == "tls" {
		ts, _ := stream["tlsSettings"].(map[string]any)
		sni := ""
		fp := ""
		if ts != nil {
			sni, _ = ts["serverName"].(string)
			if tset, _ := ts["settings"].(map[string]any); tset != nil {
				fp, _ = tset["fingerprint"].(string)
			}
		}
		if fp == "" {
			fp = "chrome"
		}
		q.Set("security", "tls")
		if sni != "" {
			q.Set("sni", sni)
		}
		q.Set("fp", fp)
	}
	if flow != "" {
		q.Set("flow", flow)
	}
	if network == "ws" {
		ws, _ := stream["wsSettings"].(map[string]any)
		if ws != nil {
			if p, _ := ws["path"].(string); p != "" {
				q.Set("path", p)
			}
			if h, _ := ws["headers"].(map[string]any); h != nil {
				if host, _ := h["Host"].(string); host != "" {
					q.Set("host", host)
				}
			}
		}
	}
	remark := inbound.Remark
	if remark == "" {
		remark = email
	}
	u := &url.URL{
		Scheme:   "vless",
		User:     url.User(uuid),
		Host:     net.JoinHostPort(remoteHost, fmt.Sprintf("%d", remotePort)),
		RawQuery: q.Encode(),
		Fragment: remark,
	}
	return u.String(), nil
}

// isLocalHost 判断一个 host 是不是本机（回环、本机出口 IP 或本机网卡 IP）
func isLocalHost(host string) bool {
	h := strings.Trim(strings.ToLower(host), "[]")
	if h == "127.0.0.1" || h == "localhost" || h == "::1" {
		return true
	}
	if ip := outboundIP(); ip != "" && h == ip {
		return true
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.String() == h {
				return true
			}
		}
	}
	return false
}

// realityPublicKey 由 REALITY 私钥推导公钥（pbk）：X25519 私钥与基点 9 做标量乘，
// 结果按 base64url（无填充）编码，与 xray x25519 的输出一致。
func realityPublicKey(privateKey string) (string, error) {
	privBytes, err := base64.RawURLEncoding.DecodeString(privateKey)
	if err != nil {
		privBytes, err = base64.StdEncoding.DecodeString(privateKey)
		if err != nil {
			return "", err
		}
	}
	if len(privBytes) != 32 {
		return "", common.NewError("私钥长度不对")
	}
	var priv, base [32]byte
	copy(priv[:], privBytes)
	base[0] = 9
	pub, err := curve25519.X25519(priv[:], base[:])
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(pub), nil
}

// =================================================================
// 下载与解压
// =================================================================

// latestRealmTag 从 GitHub API 取 realm 最新 release 的 tag（如 v2.9.6）
func latestRealmTag() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+realmGithubRepo+"/releases/latest", nil)
	if err != nil {
		return "", common.NewError("构造请求失败")
	}
	req.Header.Set("User-Agent", "X-Panel-Realm-Installer")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", common.NewError("连接 GitHub 失败，请检查服务器网络：" + err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", common.NewError(fmt.Sprintf("GitHub 返回 HTTP %d，无法获取 realm 最新版本", resp.StatusCode))
	}
	var rel realmReleaseTag
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", common.NewError("解析 GitHub 返回失败")
	}
	if rel.TagName == "" {
		return "", common.NewError("未拿到 realm 版本号")
	}
	return rel.TagName, nil
}

// realmAssetName 按本机架构取官方 release 包名
// 注意：标准包（unknown-linux-gnu）要求 glibc 2.38+，Debian 12 只有 2.36 跑不起来，
// 所以用 glibc2.28 的包（要求 glibc 2.28+，Debian 10 及以上都能跑）。
func realmAssetName() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "realm-x86_64-unknown-linux-gnu-glibc2.28.tar.gz", nil
	case "arm64":
		return "realm-aarch64-unknown-linux-gnu-glibc2.28.tar.gz", nil
	default:
		return "", common.NewError(fmt.Sprintf("当前架构 %s 没有官方 realm 预编译包", runtime.GOARCH))
	}
}

// downloadFile 下载 URL 到临时文件，返回临时文件路径
func downloadFile(rawURL string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "X-Panel-Realm-Installer")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载返回 HTTP %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp("", "realm-*.tar.gz")
	if err != nil {
		return "", err
	}
	defer tmp.Close()
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// extractRealmBinary 从 tar.gz 里取出 realm 二进制，写到临时文件并返回路径
func extractRealmBinary(tarGzPath string) (string, error) {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("不是有效的 gzip 文件：%w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) != "realm" {
			continue
		}
		tmp, err := os.CreateTemp("", "realm-bin-*")
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(tmp, tr); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
			return "", err
		}
		_ = tmp.Close()
		return tmp.Name(), nil
	}
	return "", fmt.Errorf("压缩包里没有找到 realm 二进制")
}

// =================================================================
// 命令执行
// =================================================================

// realmRunCmd 带超时的命令执行，返回合并输出；非零退出返回带输出的错误
func realmRunCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return out.String(), fmt.Errorf("命令超时（%s %s）", name, strings.Join(args, " "))
	}
	if err != nil {
		msg := strings.TrimSpace(out.String())
		if msg != "" {
			// 中文注释：systemctl 的输出可能带换行，只取最后一行
			if idx := strings.LastIndex(msg, "\n"); idx >= 0 {
				msg = msg[idx+1:]
			}
			return out.String(), fmt.Errorf("%s", msg)
		}
		return out.String(), err
	}
	return out.String(), nil
}
