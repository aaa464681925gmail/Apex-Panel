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

	// 中文注释: 移动到上次读取结束的位置，实现增量读取
	file.Seek(j.lastPosition, 0)

	scanner := bufio.NewScanner(file)

	// 中文注释: 使用正则表达式从日志行中提取 email 和 IP
	emailRegex := regexp.MustCompile(`email: ([^ ]+)`)
	ipRegex := regexp.MustCompile(`from (?:tcp:|udp:)?\[?([0-9a-fA-F\.:]+)\]?:\d+ accepted`)

	activeClientsLock.Lock()
	defer activeClientsLock.Unlock()

	now := time.Now()
	for scanner.Scan() {
		line := scanner.Text()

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

			if _, ok := ActiveClientIPs[email]; !ok {
				ActiveClientIPs[email] = make(map[string]time.Time)
			}
			ActiveClientIPs[email][ip] = now
		}
	}

	currentPosition, err := file.Seek(0, os.SEEK_END)
	if err == nil {
		if currentPosition < j.lastPosition {
			j.lastPosition = 0
		} else {
			j.lastPosition = currentPosition
		}
	}
}

// checkAllClientsLimit 中文注释: 核心功能，检查所有用户，对超限的执行封禁，对恢复的执行解封
func (j *CheckDeviceLimitJob) checkAllClientsLimit() {
	db := database.GetDB()
	var inbounds []*model.Inbound
	// 中文注释: 这里仅查询启用了设备限制(device_limit > 0)并且自身是开启状态的入站规则
	db.Where("device_limit > 0 AND enable = ?", true).Find(&inbounds)

	if len(inbounds) == 0 {
		return
	}

	// 中文注释: 获取 API 端口。如果端口为0 (说明Xray未完全启动或有问题)，则直接返回
	apiPort := j.xrayService.GetApiPort()
	if apiPort == 0 {
		return
	}
	// 中文注释: 使用获取到的端口号初始化 API 客户端
	j.xrayApi.Init(apiPort)
	defer j.xrayApi.Close()

	// 中文注释: 优化 - 在一次循环中同时获取 tag 和 protocol
	inboundInfoMap := make(map[int]struct {
		Limit     int
		Tag       string
		Protocol  model.Protocol
		InboundId int
	})
	for _, inbound := range inbounds {
		inboundInfoMap[inbound.Id] = struct {
			Limit     int
			Tag       string
			Protocol  model.Protocol
			InboundId int
		}{Limit: inbound.DeviceLimit, Tag: inbound.Tag, Protocol: inbound.Protocol, InboundId: inbound.Id}
	}

	activeClientsLock.RLock()
	clientStatusLock.Lock()
	defer activeClientsLock.RUnlock()
	defer clientStatusLock.Unlock()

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

		// =====================================================================
		// 设备限制的“观察期”逻辑 (完美解决切换网络误封问题)
		// =====================================================================

		// 场景 A：用户设备数超限，且当前未被封禁
		if activeIPCount > info.Limit && !isBanned {
			j.triggerLock.Lock()
			startTime, exists := j.violationStartTime[suffixedEmail]

			if !exists {
				// 如果是第一次发现超限，不要急着封！记录当前时间，开始“观察”
				j.violationStartTime[suffixedEmail] = time.Now()
				logger.Infof("〔观察期〕检测到用户 %s 设备超限 (%d > %d)，进入3分钟观察期，暂不封禁...", suffixedEmail, activeIPCount, info.Limit)
				j.triggerLock.Unlock()
				continue // 跳过本次循环，给用户一点时间（例如切换网络造成的双IP）
			}

			// 如果已经处于观察期，计算已持续了多久
			// 【核心设置】：这里设置为 3 分钟 (180秒)。
			if time.Since(startTime) < 3*time.Minute {
				j.triggerLock.Unlock()
				// 还在观察期内，暂不封禁
				continue
			}

			// 观察期结束，超限状态依然存在 -> 确认封禁！
			// 封禁前先清除观察记录，以便下次使用
			delete(j.violationStartTime, suffixedEmail)
			j.triggerLock.Unlock()

			// 执行原有的封禁逻辑
			if err := j.banUser(suffixedEmail, activeIPCount, &info); err != nil {
				logger.Errorf("〔设备限制〕封禁用户 %s 失败: %v", suffixedEmail, err)
			}
		}

		// 场景 B：用户恢复正常 (IP数 <= 限制)，或者已被封禁但现在设备数合规
		if activeIPCount <= info.Limit {
			// 如果该用户之前在“观察名单”里，现在正常了，直接移除名单，皆大欢喜
			j.triggerLock.Lock()
			if _, exists := j.violationStartTime[suffixedEmail]; exists {
				delete(j.violationStartTime, suffixedEmail)
				logger.Infof("〔观察期〕用户 %s 设备数量已恢复正常，观察期取消。", suffixedEmail)
			}
			j.triggerLock.Unlock()

			// 如果用户处于被封禁状态，执行解封
			if isBanned {
				if err := j.unbanUser(suffixedEmail, activeIPCount, &info); err != nil {
					logger.Errorf("〔设备限制〕解封用户 %s 失败: %v", suffixedEmail, err)
				}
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
		if _, online := ActiveClientIPs[suffixedEmail]; !online {
			_, inboundId, ok := xray.SplitXrayEmail(suffixedEmail)
			if !ok {
				logger.Warningf("〔设备限制〕无法解析已封禁键 %s 的入站后缀，跳过解封", suffixedEmail)
				continue
			}
			info, ok := inboundInfoMap[inboundId]
			if !ok {
				// 入站已关设备限制或被删：仍须解封，否则用户永久被封。
				// 按 id 直接加载入站取 Tag/Protocol（限额置 0，仅用于解封）。
				inbound, err := j.inboundService.GetInbound(inboundId)
				if err != nil || inbound == nil {
					logger.Warningf("已封禁用户 %s 的入站 %d 已不存在，跳过解封", suffixedEmail, inboundId)
					continue
				}
				info = struct {
					Limit     int
					Tag       string
					Protocol  model.Protocol
					InboundId int
				}{Limit: 0, Tag: inbound.Tag, Protocol: inbound.Protocol, InboundId: inbound.Id}
			}
			logger.Infof("已封禁用户 %s 已完全下线，执行解封操作。", suffixedEmail)

			// 调用解封函数，这种情况下：活跃IP数为0，我们直接传入0用于记录日志
			if err := j.unbanUser(suffixedEmail, 0, &info); err != nil {
				logger.Errorf("〔设备限制〕解封用户 %s 失败: %v", suffixedEmail, err)
			}
		}
	}
}

// banUser 中文注释: 封装的封禁用户函数；IP数量超限，且用户当前未被封禁 -> 执行封禁 (UUID 替换)
// suffixedEmail 为带后缀的完整邮箱（email#inboundId）；库与 xray 交互
// 一律用剥后缀后的原邮箱 + info.InboundId。返回 error：重试仍失败时
// 调用方记错，且 ClientStatus 不置已封禁（不静默成功）。
func (j *CheckDeviceLimitJob) banUser(suffixedEmail string, activeIPCount int, info *struct {
	Limit     int
	Tag       string
	Protocol  model.Protocol
	InboundId int
}) error {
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
	ClientStatus[suffixedEmail] = true
	return nil
}

// unbanUser 中文注释: 封装的解封用户函数；IP数量已恢复正常，但用户处于封禁状态 -> 执行解封 (恢复原始 UUID)
// suffixedEmail 为带后缀的完整邮箱（email#inboundId）。返回 error：
// 重试仍失败时调用方记错，且 ClientStatus 保持已封禁（下个周期重试解封）。
func (j *CheckDeviceLimitJob) unbanUser(suffixedEmail string, activeIPCount int, info *struct {
	Limit     int
	Tag       string
	Protocol  model.Protocol
	InboundId int
}) error {
	// v60-scoped: 按 (email, info.InboundId) 精确查；只按 email 取最近
	// 上线行会在同名多入站时取到另一个入站的 UUID，解封后恢复错用户。
	baseEmail, _, ok := xray.SplitXrayEmail(suffixedEmail)
	if !ok {
		// 无后缀的旧键：退回原样当原邮箱用（info.InboundId 仍为准）。
		baseEmail = suffixedEmail
	}
	_, client, err := j.inboundService.GetClientByEmailAndInbound(baseEmail, info.InboundId)
	if err != nil || client == nil {
		return fmt.Errorf("查找客户端 %s（入站 %d）失败: %w", baseEmail, info.InboundId, err)
	}
	logger.Infof("〔设备数量〕已恢复：用户 %s. 限制: %d, 当前活跃: %d. 执行解封/恢复用户。", suffixedEmail, info.Limit, activeIPCount)

	// 中文注释: 步骤一：先从 Xray-Core 中删除用于“封禁”的那个临时用户。
	// 方案3：xray 里的用户邮箱带入站后缀，删用户须用带后缀的邮箱。
	xrayEmail := xray.XrayEmail(info.InboundId, baseEmail)
	j.removeUserConfirmed(info.Tag, xrayEmail)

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
	delete(ClientStatus, suffixedEmail)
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
	logAccessP, err := os.OpenFile(xray.GetAccessPersistentLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	j.checkError(err)
	defer logAccessP.Close()

	accessLogPath, err := xray.GetAccessLogPath()
	j.checkError(err)

	file, err := os.Open(accessLogPath)
	j.checkError(err)
	defer file.Close()

	_, err = io.Copy(logAccessP, file)
	j.checkError(err)

	err = os.Truncate(accessLogPath, 0)
	j.checkError(err)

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

	accessLogPath, _ := xray.GetAccessLogPath()
	file, _ := os.Open(accessLogPath)
	defer file.Close()

	inboundClientIps := make(map[string]map[string]struct{}, 100)

	scanner := bufio.NewScanner(file)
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
	log.SetOutput(logIpFile)
	log.SetFlags(log.LstdFlags)

	for _, client := range clients {
		if client.Email == baseEmail {
			limitIp := client.LimitIP

			if limitIp > 0 && inbound.Enable {
				shouldCleanLog = true

				if limitIp < len(ips) {
					j.disAllowedIps = append(j.disAllowedIps, ips[limitIp:]...)
					for i := limitIp; i < len(ips); i++ {
						log.Printf("[LIMIT_IP] Email = %s || SRC = %s", clientEmail, ips[i])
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
