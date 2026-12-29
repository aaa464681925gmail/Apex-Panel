package job

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt" // 中文注释 (新增): 导入 fmt 包用于格式化消息
	"io"
	"log"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/logger"
	"x-ui/web/service"
	"x-ui/xray"
)

// =================================================================
// 中文注释: 以下是用于实现设备限制功能的核心代码
// =================================================================

// ActiveClientIPs 中文注释: 用于在内存中跟踪每个用户的活跃IP (TTL机制)
// 结构: map[用户email] -> map[IP地址] -> 最后活跃时间
var ActiveClientIPs = make(map[string]map[string]time.Time)
var activeClientsLock sync.RWMutex

// ClientStatus 中文注释: 用于跟踪每个用户的状态（是否因为设备超限而被禁用）
// 结构: map[用户email] -> 是否被禁用(true/false)
var ClientStatus = make(map[string]bool)
var clientStatusLock sync.RWMutex

// CheckDeviceLimitJob 中文注释: 这是我们的设备限制任务的结构体
type CheckDeviceLimitJob struct {
	inboundService service.InboundService
	xrayService    *service.XrayService
	// 中文注释: 新增 xrayApi 字段，用于持有 Xray API 客户端实例
	xrayApi xray.XrayAPI
	// lastPosition 中文注释: 用于记录上次读取 access.log 的位置，避免重复读取
	lastPosition int64
	// 〔中文注释〕: 注入 Telegram 服务用于发送通知，确保此行存在。
	telegramService service.TelegramService

	// violationStartTime: 记录用户“开始设备超限”的时间。
	// 用于实现“观察期”：刚发现超限时不封，等 3 分钟后如果还超限才封。
	violationStartTime map[string]time.Time

	// triggerLock: 保护上述 Map 的读写安全
	triggerLock sync.Mutex

	// checkMu: 串行化 checkAllClientsLimit 本身。封禁/解封含 5 秒
	// sleep 与多次 API 重试，不能再靠 clientStatusLock 全程持锁来
	// 串行（那会堵住所有读 ClientStatus/ActiveClientIPs 的路径），
	// 改由本锁串行、共享 map 只在快照与状态写入时短暂持锁。
	checkMu sync.Mutex
}

// deviceLimitInfo 某入站的设备限制判定信息（限额/标签/协议/入站 id）。
type deviceLimitInfo struct {
	Limit     int
	Tag       string
	Protocol  model.Protocol
	InboundId int
}

// RandomUUID 中文注释: 新增一个辅助函数，用于生成一个随机的 UUID
func RandomUUID() string {
	uuid := make([]byte, 16)
	rand.Read(uuid)
	uuid[6] = (uuid[6] & 0x0f) | 0x40
	uuid[8] = (uuid[8] & 0x3f) | 0x80
	return hex.EncodeToString(uuid[0:4]) + "-" + hex.EncodeToString(uuid[4:6]) + "-" + hex.EncodeToString(uuid[6:8]) + "-" + hex.EncodeToString(uuid[8:10]) + "-" + hex.EncodeToString(uuid[10:16])
}

// NewCheckDeviceLimitJob 中文注释: 创建一个新的任务实例
// 〔中文注释〕：增加一个 service.TelegramService 类型的参数。
func NewCheckDeviceLimitJob(xrayService *service.XrayService, telegramService service.TelegramService) *CheckDeviceLimitJob {
	return &CheckDeviceLimitJob{
		xrayService: xrayService,
		// 中文注释: 初始化 xrayApi 字段
		xrayApi: xray.XrayAPI{},
		// 〔中文注释〕: 将传入的 telegramService 赋值给结构体实例。
		telegramService: telegramService,

		// 初始化防抖 Map
		violationStartTime: make(map[string]time.Time),
	}
}

// Run 中文注释: 定时任务的主函数，每次定时器触发时执行
func (j *CheckDeviceLimitJob) Run() {
	// 中文注释: 检查 xray 是否正在运行，如果xray没运行，则无需执行此任务
	if !j.xrayService.IsXrayRunning() {
		return
	}

	// 1. 清理过期的IP
	j.cleanupExpiredIPs()

	// 2. 解析新的日志并更新IP列表
	j.parseAccessLog()

	// 3. 检查所有用户的设备限制状态
	j.checkAllClientsLimit()
}

// cleanupExpiredIPs 中文注释: 清理长时间不活跃的IP
func (j *CheckDeviceLimitJob) cleanupExpiredIPs() {
	activeClientsLock.Lock()
	defer activeClientsLock.Unlock()

	now := time.Now()
	// 中文注释: 活跃判断窗口(TTL): 近3分钟内出现过就算“活跃”
	const activeTTL = 3 * time.Minute
	for email, ips := range ActiveClientIPs {
		for ip, lastSeen := range ips {
			// 中文注释: 如果一个IP超过3分钟没有新的连接日志，我们就认为它已经下线
			if now.Sub(lastSeen) > activeTTL {
				delete(ActiveClientIPs[email], ip)
			}
		}
		// 中文注释: 如果一个用户的所有IP都下线了，就从大Map中移除这个用户，节省内存
		if len(ActiveClientIPs[email]) == 0 {
			delete(ActiveClientIPs, email)
		}
	}
}

// parseAccessLog 中文注释: 解析 xray access log 来获取最新的用户IP信息
func (j *CheckDeviceLimitJob) parseAccessLog() {
	logPath, err := xray.GetAccessLogPath()
	if err != nil || logPath == "none" || logPath == "" {
		return
	}

	file, err := os.Open(logPath)
	if err != nil {
		return
	}
	defer file.Close()

	// 截断检测必须在 Seek 之前：日志被小时清理截断后文件比上次位置
	// 小，旧代码先 Seek 到旧位置（越过文件尾）再扫，扫不到任何行，
	// 末尾才发现变小把位置归零——截断后新写入的整段日志被整轮跳过，
	// 且位置归零后下轮重读还会把旧行当新活跃。先 Stat 比大小，
	// 变小即从头读。
	if st, err := file.Stat(); err == nil && st.Size() < j.lastPosition {
		j.lastPosition = 0
	}
	// 中文注释: 移动到上次读取结束的位置，实现增量读取
	if _, err := file.Seek(j.lastPosition, io.SeekStart); err != nil {
		return
	}

	// 中文注释: 使用正则表达式从日志行中提取 email 和 IP
	emailRegex := regexp.MustCompile(`email: ([^\s]+)`)
	ipRegex := regexp.MustCompile(`from (?:tcp:|udp:)?\[?([0-9a-fA-F\.:]+)\]?:\d+ accepted`)

	// 先在锁外把新行解析完（只消费以 \n 结尾的完整行，半行留到下轮；
	// 位置按实际消费字节推进，不用 Seek(END) 跳过扫描期间追加的行），
	// 再持锁一次性写入，避免读文件期间堵住 cleanup/check。
	type sighting struct{ email, ip string }
	var sightings []sighting
	reader := bufio.NewReaderSize(file, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		j.lastPosition += int64(len(line))

		emailMatch := emailRegex.FindStringSubmatch(line)
		ipMatch := ipRegex.FindStringSubmatch(line)

		if len(emailMatch) > 1 && len(ipMatch) > 1 {
			// H2 修复：access log 里的邮箱带入站后缀（email#入站 id），
			// 必须按带后缀的完整邮箱分键。旧代码剥后缀后按原邮箱合并，
			// 同名客户端在入站 A（限 2 台）与 B（限 5 台）各未超、合并
			// 超 2 时会误封 A 的客户端；限额与封禁目标也因此取错入站。
			email := emailMatch[1]
			ip := ipMatch[1]

			if ip == "127.0.0.1" || ip == "::1" {
				continue
			}
			sightings = append(sightings, sighting{email, ip})
		}
	}

	activeClientsLock.Lock()
	defer activeClientsLock.Unlock()

	now := time.Now()
	for _, s := range sightings {
		if _, ok := ActiveClientIPs[s.email]; !ok {
			ActiveClientIPs[s.email] = make(map[string]time.Time)
		}
		ActiveClientIPs[s.email][s.ip] = now
	}
}

// checkAllClientsLimit 中文注释: 核心功能，检查所有用户，对超限的执行封禁，对恢复的执行解封
// 锁纪律：先在共享锁内做快照判定（观察期、待封/待解名单），释放
// activeClientsLock/clientStatusLock 后再执行 ban/unban——它们含
// 5 秒 sleep 与 API 重试，旧代码全程持两把锁执行，期间
// parseAccessLog/cleanupExpiredIPs 全被堵死。checkMu 串行化本函数
// 本身，防止两轮判定对同一用户重复封/解；ban/unban 写 ClientStatus
// 时各自短暂持 clientStatusLock。
func (j *CheckDeviceLimitJob) checkAllClientsLimit() {
	j.checkMu.Lock()
	defer j.checkMu.Unlock()

	db := database.GetDB()
	var inbounds []*model.Inbound
	// 中文注释: 这里仅查询启用了设备限制(device_limit > 0)并且自身是开启状态的入站规则
	db.Where("device_limit > 0 AND enable = ?", true).Find(&inbounds)

	// 即使当前没有启用设备限制的入站，也不能直接返回：已封禁用户
	// 可能正等着解封（入站刚关掉设备限制），第二步仍须跑；但没人
	// 被封时整轮无事可做，直接返回省掉 API 初始化。
	if len(inbounds) == 0 {
		clientStatusLock.RLock()
		anyBanned := false
		for _, banned := range ClientStatus {
			if banned {
				anyBanned = true
				break
			}
		}
		clientStatusLock.RUnlock()
		if !anyBanned {
			return
		}
	}
	apiPort := j.xrayService.GetApiPort()
	if apiPort == 0 {
		return
	}
	// 中文注释: 使用获取到的端口号初始化 API 客户端
	j.xrayApi.Init(apiPort)
	defer j.xrayApi.Close()

	inboundInfoMap := make(map[int]deviceLimitInfo, len(inbounds))
	for _, inbound := range inbounds {
		inboundInfoMap[inbound.Id] = deviceLimitInfo{Limit: inbound.DeviceLimit, Tag: inbound.Tag, Protocol: inbound.Protocol, InboundId: inbound.Id}
	}

	type limitAction struct {
		ban   bool
		email string
		count int
		info  deviceLimitInfo
		// resolveInbound: 第二步里入站不在启用限制名单中，执行阶段
		// 再按 id 加载入站取 Tag/Protocol（不在锁内查库）。
		resolveInbound int
	}
	var actions []limitAction

	// ---- 快照判定阶段（持锁，无 sleep、无 API 调用）----
	activeClientsLock.RLock()
	clientStatusLock.Lock()

	// 第一步: 处理当前在线的用户。ActiveClientIPs 的键为带后缀的完整邮箱
	// （email#inboundId），同一原邮箱在不同入站各算各的 IP 数、各取各
	// 入站的限额；不再经 GetClientTrafficByEmail 取聚合行定限额（聚合
	// 行的 InboundId 是最近活跃入站，限额与封禁目标会取错入站）。
	for suffixedEmail, ips := range ActiveClientIPs {
		_, inboundId, ok := xray.SplitXrayEmail(suffixedEmail)
		if !ok {
			logger.Warningf("〔设备限制〕跳过无入站后缀的日志邮箱 %s（方案3下不应出现）", suffixedEmail)
			continue
		}

		info, ok := inboundInfoMap[inboundId]
		if !ok || info.Limit <= 0 {
			continue
		}

		isBanned := ClientStatus[suffixedEmail]
		activeIPCount := len(ips)

		// 场景 A：用户设备数超限，且当前未被封禁（3 分钟观察期）
		if activeIPCount > info.Limit && !isBanned {
			j.triggerLock.Lock()
			startTime, exists := j.violationStartTime[suffixedEmail]
			switch {
			case !exists:
				// 第一次发现超限：记录时间进入观察期，暂不封禁
				// （给切换网络造成的双 IP 留恢复时间）。
				j.violationStartTime[suffixedEmail] = time.Now()
				logger.Infof("〔观察期〕检测到用户 %s 设备超限 (%d > %d)，进入3分钟观察期，暂不封禁...", suffixedEmail, activeIPCount, info.Limit)
			case time.Since(startTime) < 3*time.Minute:
				// 还在观察期内，暂不封禁。
			default:
				// 观察期结束仍超限 -> 确认封禁；先清除观察记录。
				delete(j.violationStartTime, suffixedEmail)
				actions = append(actions, limitAction{ban: true, email: suffixedEmail, count: activeIPCount, info: info})
			}
			j.triggerLock.Unlock()
			continue
		}

		// 场景 B：用户恢复正常 (IP数 <= 限制)，或者已被封禁但现在设备数合规
		if activeIPCount <= info.Limit {
			j.triggerLock.Lock()
			if _, exists := j.violationStartTime[suffixedEmail]; exists {
				delete(j.violationStartTime, suffixedEmail)
				logger.Infof("〔观察期〕用户 %s 设备数量已恢复正常，观察期取消。", suffixedEmail)
			}
			j.triggerLock.Unlock()

			if isBanned {
				actions = append(actions, limitAction{email: suffixedEmail, count: activeIPCount, info: info})
			}
		}
	}

	// 第二步: 专门处理那些“已被封禁”但“已不在线”的用户，为他们解封。
	// ClientStatus 的键同样是带后缀的完整邮箱，按后缀解析入站 id 取限额
	// 信息，不再经 GetClientTrafficByEmail 取聚合行。
	for suffixedEmail, isBanned := range ClientStatus {
		if !isBanned {
			continue
		}
		if _, online := ActiveClientIPs[suffixedEmail]; online {
			continue
		}
		_, inboundId, ok := xray.SplitXrayEmail(suffixedEmail)
		if !ok {
			logger.Warningf("〔设备限制〕无法解析已封禁键 %s 的入站后缀，跳过解封", suffixedEmail)
			continue
		}
		if info, ok := inboundInfoMap[inboundId]; ok {
			actions = append(actions, limitAction{email: suffixedEmail, count: 0, info: info})
		} else {
			// 入站已关设备限制或被删：仍须解封，否则用户永久被封；
			// 执行阶段按 id 加载入站。
			actions = append(actions, limitAction{email: suffixedEmail, count: 0, resolveInbound: inboundId})
		}
	}

	clientStatusLock.Unlock()
	activeClientsLock.RUnlock()

	// ---- 执行阶段（不持共享锁，sleep/API 重试不堵其他路径）----
	for _, act := range actions {
		info := act.info
		if act.resolveInbound > 0 {
			inbound, err := j.inboundService.GetInbound(act.resolveInbound)
			if err != nil || inbound == nil {
				logger.Warningf("已封禁用户 %s 的入站 %d 已不存在，跳过解封", act.email, act.resolveInbound)
				continue
			}
			info = deviceLimitInfo{Limit: 0, Tag: inbound.Tag, Protocol: inbound.Protocol, InboundId: inbound.Id}
			logger.Infof("已封禁用户 %s 已完全下线，执行解封操作。", act.email)
		}
		if act.ban {
			if err := j.banUser(act.email, act.count, &info); err != nil {
				logger.Errorf("〔设备限制〕封禁用户 %s 失败: %v", act.email, err)
			}
		} else if err := j.unbanUser(act.email, act.count, &info); err != nil {
			logger.Errorf("〔设备限制〕解封用户 %s 失败: %v", act.email, err)
		}
	}
}

// banUser 中文注释: 封装的封禁用户函数；IP数量超限，且用户当前未被封禁 -> 执行封禁 (UUID 替换)
// suffixedEmail 为带后缀的完整邮箱（email#inboundId）；库与 xray 交互
// 一律用剥后缀后的原邮箱 + info.InboundId。返回 error：重试仍失败时
// 调用方记错，且 ClientStatus 不置已封禁（不静默成功）。
func (j *CheckDeviceLimitJob) banUser(suffixedEmail string, activeIPCount int, info *deviceLimitInfo) error {
	// =================================================================
	// 这一行代码是整个解封逻辑的灵魂！
	// GetClientByEmailAndInbound 函数会去查询您的数据库 (x-ui.db)，
	// 找到 `inbounds` 表，解析其中的 `settings` 字段，并从中去，
	// 读取出您最初设置的、最原始、最正确的用户信息（包括最原始的UUID），
	// 然后把它赋值给 `client` 这个变量；此时，`client` 变量就持有了那个“老链接”的正确原始 UUID。
	// v60-scoped: 按 (email, info.InboundId) 精确查；只按 email 取最近
	// 上线行会在同名多入站时取到另一个入站的 UUID，封禁后恢复错用户。
	// =================================================================
	baseEmail, _, ok := xray.SplitXrayEmail(suffixedEmail)
	if !ok {
		// 无后缀的旧键：退回原样当原邮箱用（info.InboundId 仍为准）。
		baseEmail = suffixedEmail
	}
	_, client, err := j.inboundService.GetClientByEmailAndInbound(baseEmail, info.InboundId)
	if err != nil || client == nil {
		return fmt.Errorf("查找客户端 %s（入站 %d）失败: %w", baseEmail, info.InboundId, err)
	}
	logger.Infof("〔设备限制〕超限：用户 %s. 限制: %d, 当前活跃: %d. 执行封禁掐网。", suffixedEmail, info.Limit, activeIPCount)

	// 〔中文注释〕: 以下是发送 Telegram 通知的核心代码，
	// 它会调用我们注入的 telegramService 的 SendMessage 方法。
	go func() {
		// 〔中文注释〕: 在调用前，先判断服务实例是否为 nil，增加代码健壮性。
		if j.telegramService == nil {
			return
		}
		tgMessage := fmt.Sprintf(
			"<b>〔X-Panel面板〕设备超限提醒</b>\n\n"+
				"  ------------------------------------\n"+
				"  👤 用户 Email：%s\n"+
				"  🖥️ 设备限制数量：%d\n"+
				"  🌐 当前在线IP数：%d\n"+
				"  ------------------------------------\n\n"+
				"<b><i>⚠ 该用户已被自动掐网封禁！</i></b>",
			baseEmail, info.Limit, activeIPCount,
		)
		// 〔中文注释〕: 调用接口方法发送消息。
		err := j.telegramService.SendMessage(tgMessage)
		if err != nil {
			logger.Warningf("发送 Telegram 封禁通知失败: %v", err)
		}
	}()

	// 中文注释: 步骤一：先从 Xray-Core 中删除该用户。
	// 方案3：xray 里的用户邮箱带入站后缀，删用户须用带后缀的邮箱。
	xrayEmail := xray.XrayEmail(info.InboundId, baseEmail)
	j.removeUserConfirmed(info.Tag, xrayEmail)

	// =================================================================
	// 中文注释: 增加 5000 毫秒延时，解决竞态条件问题
	time.Sleep(5000 * time.Millisecond)
	// =================================================================

	// 中文注释: 创建一个带有随机UUID/Password的临时客户端配置用于“封禁”
	tempClient := *client

	// 适用于 VMess/VLESS
	if tempClient.ID != "" {
		tempClient.ID = RandomUUID()
	}

	// 适用于 Trojan/Shadowsocks/Socks
	if tempClient.Password != "" {
		tempClient.Password = RandomUUID()
	}

	var clientMap map[string]interface{}
	clientJson, _ := json.Marshal(tempClient)
	json.Unmarshal(clientJson, &clientMap)
	// 方案3：交给 xray 的邮箱带入站后缀（临时封禁用户同样）。
	clientMap["email"] = xrayEmail

	// 中文注释: 步骤二：将这个带有错误UUID/Password的临时用户添加回去。
	// 客户端持有的还是旧的UUID，自然就无法通过验证，从而达到了“封禁”的效果。
	if err := j.addUserWithRetry(string(info.Protocol), info.Tag, clientMap); err != nil {
		logger.Errorf("通过API封禁用户 %s 失败（已重试 3 次）: %v", suffixedEmail, err)
		return err
	}
	// 中文注释: 封禁成功后，在内存中标记该用户为“已封禁”状态。
	clientStatusLock.Lock()
	ClientStatus[suffixedEmail] = true
	clientStatusLock.Unlock()
	return nil
}

// unbanUser 中文注释: 封装的解封用户函数；IP数量已恢复正常，但用户处于封禁状态 -> 执行解封 (恢复原始 UUID)
// suffixedEmail 为带后缀的完整邮箱（email#inboundId）。返回 error：
// 重试仍失败时调用方记错，且 ClientStatus 保持已封禁（下个周期重试解封）。
func (j *CheckDeviceLimitJob) unbanUser(suffixedEmail string, activeIPCount int, info *deviceLimitInfo) error {
	// v60-scoped: 按 (email, info.InboundId) 精确查；只按 email 取最近
	// 上线行会在同名多入站时取到另一个入站的 UUID，解封后恢复错用户。
	baseEmail, _, ok := xray.SplitXrayEmail(suffixedEmail)
	if !ok {
		// 无后缀的旧键：退回原样当原邮箱用（info.InboundId 仍为准）。
		baseEmail = suffixedEmail
	}
	traffic, client, err := j.inboundService.GetClientByEmailAndInbound(baseEmail, info.InboundId)
	if err != nil || client == nil {
		return fmt.Errorf("查找客户端 %s（入站 %d）失败: %w", baseEmail, info.InboundId, err)
	}
	logger.Infof("〔设备数量〕已恢复：用户 %s. 限制: %d, 当前活跃: %d. 执行解封/恢复用户。", suffixedEmail, info.Limit, activeIPCount)

	// 中文注释: 步骤一：先从 Xray-Core 中删除用于“封禁”的那个临时用户。
	// 方案3：xray 里的用户邮箱带入站后缀，删用户须用带后缀的邮箱。
	xrayEmail := xray.XrayEmail(info.InboundId, baseEmail)
	j.removeUserConfirmed(info.Tag, xrayEmail)

	// 已禁用/已到期的客户端只删临时封禁用户、绝不把原用户加回 xray：
	// 封禁期间被管理员禁用、或到期被 disableInvalidClients 禁用的，
	// 旧代码解封时会原样复活，绕过禁用。settings 客户端与
	// client_traffics 行任一侧显示禁用/到期都算（两侧同步可能有窗口；
	// 超量断网的客户端行 Enable 已被置 false，一并覆盖；超量限速
	// 不断网的 Enable 仍为 true，照常恢复由 guard 限速）。
	// expiryTime<0 是“首次连接后计时”的未激活状态，不算到期。
	nowMs := time.Now().Unix() * 1000
	disabled := !client.Enable || (client.ExpiryTime > 0 && client.ExpiryTime <= nowMs)
	if traffic != nil && (!traffic.Enable || (traffic.ExpiryTime > 0 && traffic.ExpiryTime <= nowMs)) {
		disabled = true
	}
	if disabled {
		logger.Infof("〔设备限制〕用户 %s 已禁用/到期，解封只清除临时用户，不恢复原用户。", suffixedEmail)
		clientStatusLock.Lock()
		delete(ClientStatus, suffixedEmail)
		clientStatusLock.Unlock()
		return nil
	}

	// =================================================================
	// 中文注释: 同样增加 5000 毫秒延时，确保解封操作的稳定性
	time.Sleep(5000 * time.Millisecond)
	// =================================================================

	var clientMap map[string]interface{}
	clientJson, _ := json.Marshal(client)
	json.Unmarshal(clientJson, &clientMap)
	// 方案3：交给 xray 的邮箱带入站后缀。
	clientMap["email"] = xrayEmail

	// 中文注释: 步骤二：将数据库中原始的、正确的用户信息重新添加回 Xray-Core，从而实现“解封”。
	if err := j.addUserWithRetry(string(info.Protocol), info.Tag, clientMap); err != nil {
		logger.Errorf("通过API恢复用户 %s 失败（已重试 3 次）: %v", suffixedEmail, err)
		return err
	}
	// 中文注释: 解封成功后，从内存中移除该用户的“已封禁”状态标记。
	clientStatusLock.Lock()
	delete(ClientStatus, suffixedEmail)
	clientStatusLock.Unlock()
	return nil
}

// removeUserConfirmed 从 xray 删除用户并探针确认已移除。
// 背景：client-guard 每 10 秒 reconciliation 会把库里 enable 但 xray 里
// 缺失的客户端按库里原 UUID 补加回来，正好落在 ban/unban「Remove → 睡
// 5 秒 → Add」的窗口内撞车。xray 的 HandlerService 没有“查用户是否
// 存在”的接口，但 VLESS/VMess 的 RemoveUser 在邮箱不存在时明确报
// "User <email> not found."（xray-core proxy/vless/validator.go Del、
// proxy/vmess/inbound RemoveUser），存在时返回 nil，可作探针：首删后
// 最多再探 2 次——探针报 not found 即确认已移除；探针返回 nil 说明窗
// 口内有人又把同邮箱用户补加了回来，本次探针已顺手删掉，再探一次确
// 认；其他错误视为无法确认，记日志后返回（Add 的 already-exists 重
// 试是最后一道防线）。注意：个别协议的 RemoveUser 在用户不存在时也
// 可能返回 nil，探针对它们只是无害的重复删除，不影响正确性。
func (j *CheckDeviceLimitJob) removeUserConfirmed(tag, xrayEmail string) {
	if err := j.xrayApi.RemoveUser(tag, xrayEmail); err != nil {
		if strings.Contains(err.Error(), "not found") {
			logger.Debugf("〔设备限制〕用户 %s 在 xray 里已不存在，无需删除", xrayEmail)
			return
		}
		logger.Warningf("〔设备限制〕删除用户 %s 失败: %v（继续探针确认）", xrayEmail, err)
	}
	for i := 0; i < 2; i++ {
		time.Sleep(200 * time.Millisecond)
		err := j.xrayApi.RemoveUser(tag, xrayEmail)
		if err == nil {
			// 窗口内被补加回来一个同邮箱用户（guard reconciliation），
			// 本次探针已删掉它；再探一次确认。
			logger.Warningf("〔设备限制〕探针删除 %s 成功：窗口内有人补加了同邮箱用户，已清除", xrayEmail)
			continue
		}
		if strings.Contains(err.Error(), "not found") {
			return
		}
		logger.Warningf("〔设备限制〕探针删除用户 %s 失败: %v（无法确认，继续）", xrayEmail, err)
		return
	}
}

// addUserWithRetry 向 xray 添加用户，处理 guard 竞态导致的 already exists。
// guard 在 Remove → Add 窗口内按库里原 UUID 把用户补加回来时，Add 会报
// "User <email> already exists."（xray-core proxy/vless/validator.go
// Add）：此时再 Remove 一次（删掉 guard 补加的原用户）后重试 Add，
// 最多 3 次；仍失败返回明确错误，调用方不得把本次封禁/解封记为成功。
func (j *CheckDeviceLimitJob) addUserWithRetry(protocol, tag string, clientMap map[string]interface{}) error {
	xrayEmail, _ := clientMap["email"].(string)
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		err = j.xrayApi.AddUser(protocol, tag, clientMap)
		if err == nil {
			return nil
		}
		if !strings.Contains(err.Error(), "already exists") {
			return err
		}
		logger.Warningf("〔设备限制〕AddUser %s 报 already exists（第 %d/3 次，疑似 guard 窗口内补加），重新删除后重试", xrayEmail, attempt)
		if rerr := j.xrayApi.RemoveUser(tag, xrayEmail); rerr != nil && !strings.Contains(rerr.Error(), "not found") {
			logger.Warningf("〔设备限制〕重试前删除 %s 失败: %v", xrayEmail, rerr)
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("AddUser %s 失败，已重试 3 次仍报 already exists: %w", xrayEmail, err)
}

type CheckClientIpJob struct {
	lastClear     int64
	disAllowedIps []string
	// H4: getInboundByEmail 按后缀 id 加载入站须走 InboundService.GetInbound；
	// GetInbound/GetClients 只读库，零值可用。
	inboundService service.InboundService
}

var job *CheckClientIpJob

func NewCheckClientIpJob() *CheckClientIpJob {
	job = new(CheckClientIpJob)
	return job
}

func (j *CheckClientIpJob) Run() {
	if j.lastClear == 0 {
		j.lastClear = time.Now().Unix()
	}

	iplimitActive := j.hasLimitIp()
	f2bInstalled := j.checkFail2BanInstalled()
	isAccessLogAvailable := j.checkAccessLogAvailable(iplimitActive)

	if isAccessLogAvailable {
		if runtime.GOOS == "windows" {
			if iplimitActive {
				j.processLogFile()
			}
		} else {
			if iplimitActive {
				if f2bInstalled {
					j.processLogFile()
				} else {
					if !f2bInstalled {
						logger.Warning("[LimitIP] Fail2Ban is not installed, Please install Fail2Ban from the x-ui bash menu.")
					}
				}
			}
		}
	}

	// 修复（apex62）：不再每轮截断 access log。旧任务每 10 秒截断会与新任务
	// CheckDeviceLimitJob 的增量读取竞态：限流客户端（limitIp>0）的日志行
	// 在新任务下次读取前就被截掉，新任务永远看不到超限、封禁永不触发
	// （实测：limitIp=1 的 test-ban61-001 两轮冒烟 0 观察；同条件
	// limitIp=0 的 test-race-001 一测就有观察）。只按小时清理，
	// 日志最多积累 1 小时流量（RN 约数百 KB~数 MB），新任务 10 秒读一次，
	// 小时清理造成的最多 10 秒窗口丢失可忽略（IP 在内存里有 3 分钟 TTL，
	// 探针每 30 秒刷新一次）。
	if isAccessLogAvailable && time.Now().Unix()-j.lastClear > 3600 {
		j.clearAccessLog()
	}
}

func (j *CheckClientIpJob) clearAccessLog() {
	// 每一步失败都必须 return：旧代码只 checkError 记日志就继续，
	// OpenFile/Open 失败时 logAccessP/file 为 nil，defer Close 与
	// io.Copy 直接 nil panic，整个任务崩掉。
	logAccessP, err := os.OpenFile(xray.GetAccessPersistentLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		j.checkError(err)
		return
	}
	defer logAccessP.Close()

	accessLogPath, err := xray.GetAccessLogPath()
	if err != nil || accessLogPath == "none" || accessLogPath == "" {
		j.checkError(err)
		return
	}

	file, err := os.Open(accessLogPath)
	if err != nil {
		j.checkError(err)
		return
	}
	defer file.Close()

	if _, err := io.Copy(logAccessP, file); err != nil {
		// 拷贝不完整时绝不能截断源日志，否则未拷走的部分直接丢失。
		j.checkError(err)
		return
	}

	if err := os.Truncate(accessLogPath, 0); err != nil {
		j.checkError(err)
		// 已完整拷入持久日志；截断失败也推进 lastClear，避免每轮
		// 重复拷贝整份日志把持久文件撑爆，下个小时再试截断。
	}
	j.lastClear = time.Now().Unix()
}

func (j *CheckClientIpJob) hasLimitIp() bool {
	db := database.GetDB()
	var inbounds []*model.Inbound

	err := db.Model(model.Inbound{}).Find(&inbounds).Error
	if err != nil {
		return false
	}

	for _, inbound := range inbounds {
		if inbound.Settings == "" {
			continue
		}

		settings := map[string][]model.Client{}
		json.Unmarshal([]byte(inbound.Settings), &settings)
		clients := settings["clients"]

		for _, client := range clients {
			limitIp := client.LimitIP
			if limitIp > 0 {
				return true
			}
		}
	}

	return false
}

func (j *CheckClientIpJob) processLogFile() bool {

	ipRegex := regexp.MustCompile(`from (?:tcp:|udp:)?\[?([0-9a-fA-F\.:]+)\]?:\d+ accepted`)
	emailRegex := regexp.MustCompile(`email: (.+)$`)

	accessLogPath, err := xray.GetAccessLogPath()
	if err != nil || accessLogPath == "none" || accessLogPath == "" {
		return false
	}
	file, err := os.Open(accessLogPath)
	if err != nil {
		// 旧代码忽略错误直接 defer file.Close()，Open 失败时
		// file 为 nil 直接 panic。
		logger.Warning("[LimitIP] open access log failed:", err)
		return false
	}
	defer file.Close()

	inboundClientIps := make(map[string]map[string]struct{}, 100)

	scanner := bufio.NewScanner(file)
	// 单行可能很长，放大 buffer；默认 64K 上限会让 scanner 在长行处
	// 直接报错停扫，后面的行全漏。
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()

		ipMatches := ipRegex.FindStringSubmatch(line)
		if len(ipMatches) < 2 {
			continue
		}

		ip := ipMatches[1]

		if ip == "127.0.0.1" || ip == "::1" {
			continue
		}

		emailMatches := emailRegex.FindStringSubmatch(line)
		if len(emailMatches) < 2 {
			continue
		}
		// H4 约定：行键统一为带后缀的完整邮箱（email#inboundId），不要
		// 去后缀。access log 里的邮箱本就带后缀，行键原样用它。
		email := strings.TrimSpace(emailMatches[1])

		if _, exists := inboundClientIps[email]; !exists {
			inboundClientIps[email] = make(map[string]struct{})
		}
		inboundClientIps[email][ip] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		logger.Warning("[LimitIP] scan access log failed:", err)
	}

	shouldCleanLog := false
	for email, uniqueIps := range inboundClientIps {

		ips := make([]string, 0, len(uniqueIps))
		for ip := range uniqueIps {
			ips = append(ips, ip)
		}
		sort.Strings(ips)

		clientIpsRecord, err := j.getInboundClientIps(email)
		if err != nil {
			j.addInboundClientIps(email, ips)
			// H4：首见的行也要算限额（记 [LIMIT_IP] 与 disAllowedIps）。
			// apex62：日志清理已改为只按小时触发，shouldCleanLog 不再驱动清理。
			shouldCleanLog = j.checkIpLimitAndLog(email, ips) || shouldCleanLog
			continue
		}

		shouldCleanLog = j.updateInboundClientIps(clientIpsRecord, email, ips) || shouldCleanLog
	}

	return shouldCleanLog
}

// apex71: only check the binary exists via LookPath; never execute it.
// This job runs every 10s and fail2ban-client is a Python program —
// actually running it each cycle piled up under load and saturated a
// single-core host (RN load 79, 2026-12-24).
func (j *CheckClientIpJob) checkFail2BanInstalled() bool {
	_, err := exec.LookPath("fail2ban-client")
	return err == nil
}

func (j *CheckClientIpJob) checkAccessLogAvailable(iplimitActive bool) bool {
	accessLogPath, err := xray.GetAccessLogPath()
	if err != nil {
		return false
	}

	if accessLogPath == "none" || accessLogPath == "" {
		if iplimitActive {
			logger.Warning("[LimitIP] Access log path is not set, Please configure the access log path in Xray configs.")
		}
		return false
	}

	return true
}

func (j *CheckClientIpJob) checkError(e error) {
	if e != nil {
		logger.Warning("client ip job err:", e)
	}
}

func (j *CheckClientIpJob) getInboundClientIps(clientEmail string) (*model.InboundClientIps, error) {
	db := database.GetDB()
	InboundClientIps := &model.InboundClientIps{}
	err := db.Model(model.InboundClientIps{}).Where("client_email = ?", clientEmail).First(InboundClientIps).Error
	if err != nil {
		return nil, err
	}
	return InboundClientIps, nil
}

func (j *CheckClientIpJob) addInboundClientIps(clientEmail string, ips []string) error {
	inboundClientIps := &model.InboundClientIps{}
	jsonIps, err := json.Marshal(ips)
	j.checkError(err)

	inboundClientIps.ClientEmail = clientEmail
	inboundClientIps.Ips = string(jsonIps)

	db := database.GetDB()
	tx := db.Begin()

	defer func() {
		if err == nil {
			tx.Commit()
		} else {
			tx.Rollback()
		}
	}()

	err = tx.Save(inboundClientIps).Error
	if err != nil {
		return err
	}
	return nil
}

func (j *CheckClientIpJob) updateInboundClientIps(inboundClientIps *model.InboundClientIps, clientEmail string, ips []string) bool {
	jsonIps, err := json.Marshal(ips)
	if err != nil {
		logger.Error("failed to marshal IPs to JSON:", err)
		return false
	}

	inboundClientIps.ClientEmail = clientEmail
	inboundClientIps.Ips = string(jsonIps)

	// H4 修复：限额判定只决定 shouldCleanLog，绝不能挡住 db.Save。
	// 旧代码在 getInboundByEmail 失败（带后缀的邮箱 LIKE 不上存原邮箱
	// 的 settings）处提前 return，Save 永远走不到，行被冻结；且
	// client.Email 与带后缀的 clientEmail 直接比较永不相等，
	// shouldCleanLog 恒 false，access log 永远不清。
	shouldCleanLog := j.checkIpLimitAndLog(clientEmail, ips)

	db := database.GetDB()
	if err := db.Save(inboundClientIps).Error; err != nil {
		logger.Error("failed to save inboundClientIps:", err)
		return false
	}

	return shouldCleanLog
}

// checkIpLimitAndLog 按带后缀的完整邮箱（email#inboundId）查该客户端
// 在对应入站的 limitIp，超限则记 disAllowedIps 并写 IP 限流日志。
// 返回值只表示“该客户端开了限 IP 且入站启用中”（即本轮日志已被消费
// 进库、可以清理 access log），与 updateInboundClientIps 的 Save 解耦：
// 查不到入站/限额时返回 false，但绝不阻止 IP 行落库。
func (j *CheckClientIpJob) checkIpLimitAndLog(clientEmail string, ips []string) bool {
	inbound, err := j.getInboundByEmail(clientEmail)
	if err != nil {
		logger.Errorf("failed to fetch inbound settings for email %s: %s", clientEmail, err)
		return false
	}

	if inbound.Settings == "" {
		logger.Debug("wrong data:", inbound)
		return false
	}

	// settings 里存的是原邮箱，须用剥后缀后的原邮箱比对。
	baseEmail, _, ok := xray.SplitXrayEmail(clientEmail)
	if !ok {
		baseEmail = clientEmail
	}

	settings := map[string][]model.Client{}
	json.Unmarshal([]byte(inbound.Settings), &settings)
	clients := settings["clients"]
	shouldCleanLog := false
	j.disAllowedIps = []string{}

	logIpFile, err := os.OpenFile(xray.GetIPLimitLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		logger.Errorf("failed to open IP limit log file: %s", err)
		return false
	}
	defer logIpFile.Close()
	// 用本地 logger 写 IP 限流日志，绝不能 log.SetOutput 改全局
	// 标准库 logger：那会把进程里所有 log.Printf 永久重定向到这个
	// 随后就被 Close 的文件，后续日志全丢/写已关文件。
	ipLogger := log.New(logIpFile, "", log.LstdFlags)

	for _, client := range clients {
		if client.Email == baseEmail {
			limitIp := client.LimitIP

			if limitIp > 0 && inbound.Enable {
				shouldCleanLog = true

				if limitIp < len(ips) {
					j.disAllowedIps = append(j.disAllowedIps, ips[limitIp:]...)
					for i := limitIp; i < len(ips); i++ {
						ipLogger.Printf("[LIMIT_IP] Email = %s || SRC = %s", clientEmail, ips[i])
					}
				}
			}
		}
	}

	sort.Strings(j.disAllowedIps)

	if len(j.disAllowedIps) > 0 {
		logger.Debug("disAllowedIps:", j.disAllowedIps)
	}

	return shouldCleanLog
}

func (j *CheckClientIpJob) getInboundByEmail(clientEmail string) (*model.Inbound, error) {
	// H4 修复：不再用 settings LIKE %email% 查入站——settings 里存的
	// 是原邮箱，带 #id 后缀的邮箱永远 LIKE 不上（record not found）。
	// 改为解析后缀取入站 id，直接按 id 加载入站（GetInbound），再校验
	// 剥后缀后的原邮箱确在该入站的 clients 里。
	baseEmail, inboundId, ok := xray.SplitXrayEmail(clientEmail)
	if !ok {
		return nil, fmt.Errorf("email %s has no valid #inboundId suffix", clientEmail)
	}

	inbound, err := j.inboundService.GetInbound(inboundId)
	if err != nil {
		return nil, err
	}

	clients, err := j.inboundService.GetClients(inbound)
	if err != nil {
		return nil, err
	}
	for _, client := range clients {
		if client.Email == baseEmail {
			return inbound, nil
		}
	}
	return nil, fmt.Errorf("email %s not found in inbound %d", baseEmail, inboundId)
}
