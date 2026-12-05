package service

import (
	"bufio"
	"os"
	"regexp"
	"sync"

	"x-ui/logger"
	"x-ui/xray"
)

// v56-perinbound: xray 只给两种统计，入站统计按 tag（inbound>>>tag>>>traffic），
// 用户统计按 email 全局（user>>>email>>>traffic），没有“某入站上的某用户”
// 这一维。所以同一个 email 挂在多个入站上时，10 秒同步拿到的用户增量不知
// 道该记到哪个入站名下。本文件用 xray access log 做归属：日志每行同时有
// 入站 tag 和 email（[inbound-10447 -> ...] email: xxx），增量读取、只记
// 每个 email 最后一次出现的入站 tag。绝大多数情况下一个客户端同一时间只
// 走一个入站，last-seen 就是准确归属；切换入站的瞬间最多错一个 10 秒窗口
// 的增量，且下一次同步即纠正，不会累积。
// 方案3：xray 邮箱带入站后缀（email#入站 id）后，后缀本身就是归属，
// 同步不再需要 last-seen；本文件只给无后缀的老数据回退用。
// 读取方式与 CheckDeviceLimitJob.parseAccessLog 相同（增量 + 截断检测），
// 但只解析 tag/email，不与设备限制任务共享状态，互不干扰。
// access log 会被 CheckDeviceLimitJob 定期截断，文件变小即视为已截断，
// 从头重读。

var (
	attribMu       sync.Mutex
	attribPosition int64
	attribLastSeen = make(map[string]string)
	// 测试用：为空时按 xray 配置解析真实路径。
	attribLogPathOverride string
)

// SetTrafficAttributionLogPath 仅供测试注入临时 access log，线上不要调用。
func SetTrafficAttributionLogPath(path string) {
	attribMu.Lock()
	defer attribMu.Unlock()
	attribLogPathOverride = path
	attribPosition = 0
	attribLastSeen = make(map[string]string)
}

// ResetTrafficAttribution 仅供测试清空状态。
func ResetTrafficAttribution() {
	attribMu.Lock()
	defer attribMu.Unlock()
	attribPosition = 0
	attribLastSeen = make(map[string]string)
}

var (
	// 方案3附带修：xray access log 的入站分隔符有 -> 与 >> 两种（bwg 上
	// 29% 的行是 >>），旧正则只认 -> 会丢信号；两种都认。
	// 另：日志里的邮箱带入站后缀（email#入站 id），存 last-seen 时剥
	// 后缀按原邮箱记——后缀本身就是归属信号，last-seen 只给无后缀的
	// 老数据回退用。
	attribTagRegex   = regexp.MustCompile(`\[(inbound-[^\s\]]+)\s*(?:->|>>)`)
	attribEmailRegex = regexp.MustCompile(`email: ([^ ]+)`)
)

// RefreshTrafficAttribution 增量读取 access log，更新 email -> 入站 tag。
// 由 10 秒流量任务每轮调用一次；日志不存在或未配置时静默返回。
func RefreshTrafficAttribution() {
	attribMu.Lock()
	defer attribMu.Unlock()

	logPath := attribLogPathOverride
	if logPath == "" {
		p, err := xray.GetAccessLogPath()
		if err != nil || p == "none" || p == "" {
			return
		}
		logPath = p
	}

	file, err := os.Open(logPath)
	if err != nil {
		return
	}
	defer file.Close()

	st, err := file.Stat()
	if err != nil {
		return
	}
	// 日志被截断（文件比上次位置小），从头重读。
	// v58 (bug 7): 截断后旧的 last-seen 一律作废——截断前的 tag 可能
	// 对应已被删/已切换的入站，继续用它归属会把增量记到错的入站。
	// 清空后重新从新日志里积累；积累完成前多入站客户端暂不归属
	// 到客户端行（只记入站一级），不猜。
	if st.Size() < attribPosition {
		attribPosition = 0
		attribLastSeen = make(map[string]string)
	}
	if _, err := file.Seek(attribPosition, 0); err != nil {
		return
	}

	scanner := bufio.NewScanner(file)
	// 单行可能很长，放大 buffer，避免长行被截断导致漏解析。
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		tagMatch := attribTagRegex.FindStringSubmatch(line)
		emailMatch := attribEmailRegex.FindStringSubmatch(line)
		if len(tagMatch) > 1 && len(emailMatch) > 1 {
			attribLastSeen[xray.StripXrayEmailSuffix(emailMatch[1])] = tagMatch[1]
		}
	}
	if err := scanner.Err(); err != nil {
		logger.Debug("traffic attribution: access log scan error:", err)
	}

	pos, err := file.Seek(0, 2)
	if err == nil {
		attribPosition = pos
	}
}

// LastSeenInboundTag 返回该 email 最后一次在 access log 里出现的入站 tag，
// 没有记录时返回 ""。
func LastSeenInboundTag(email string) string {
	attribMu.Lock()
	defer attribMu.Unlock()
	return attribLastSeen[email]
}
