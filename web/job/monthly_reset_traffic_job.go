package job

import (
	"time"

	"x-ui/logger"
	"x-ui/web/service"
)

// v57-monthly: 每月 1 号北京时间 00:00 自动重置——只清开启了单个客户端
// 每月重置（client_traffics.monthly_reset=1）的行，按 (inbound_id, email)
// 逐行清零并从所属入站扣减（ResetSingleClientTrafficByInbound，同一事务）。
// 从一开始就没有全局“清全部”开关/分支：全局开关
// monthlyResetTrafficEnable 只控制“是否执行每月重置任务”本身，
// 不控制清零范围（绝不重蹈每日重置 bug 1 的覆辙）。
// 与每日重置完全独立：开关、月份键（"2006-01"）、清零范围互不影响；
// monthly_reset=1 的客户端不受每日重置影响，daily_reset=1 的也不受
// 每月重置影响（除非两个开关都开了）。
//
// 时区：固定北京时间 Asia/Shanghai，与每日重置共用 ShanghaiNow。
// 不改出站流量、流量限额、到期时间，不删除入站或客户端。
// 幂等：以北京时间月份为键，某行 lastDate == 当月时不再重复执行。
type MonthlyResetTrafficJob struct {
	settingService service.SettingService
	inboundService service.InboundService
	xrayService    service.XrayService
}

func NewMonthlyResetTrafficJob() *MonthlyResetTrafficJob {
	return new(MonthlyResetTrafficJob)
}

func shanghaiThisMonth() string {
	return ShanghaiNow().Format("2006-01")
}

// ensureEnabled reports whether the monthly job should run. apex70
// self-heal: if the global switch is off but some client already has
// monthly_reset=1, turn the global switch on and run. With no such
// client, stay off.
func (j *MonthlyResetTrafficJob) ensureEnabled() bool {
	enabled, err := j.settingService.GetMonthlyResetTrafficEnabled()
	if err != nil {
		logger.Warning("monthly auto-reset: get toggle failed:", err)
		return false
	}
	if enabled {
		return true
	}
	traffics, err := j.inboundService.GetMonthlyResetClientTraffics()
	if err != nil {
		logger.Warning("monthly auto-reset: get clients failed:", err)
		return false
	}
	if len(traffics) == 0 {
		return false
	}
	if err := j.settingService.SetMonthlyResetTrafficEnabled(true); err != nil {
		logger.Warning("monthly auto-reset: enable global switch failed:", err)
		return false
	}
	logger.Infof("monthly auto-reset: global switch was off but %d client(s) have monthly reset enabled; turned it on (apex70)", len(traffics))
	return true
}

// Run 由每月 1 号北京时间 00:00 定时任务调用。只清 monthly_reset=1 的
// 客户端行；全局开关关但已有客户端开每月重置时自愈打开（apex70）。
func (j *MonthlyResetTrafficJob) Run() {
	if !j.ensureEnabled() {
		return
	}
	j.resetPerClientForMonth(shanghaiThisMonth(), "scheduled", false)
}

// CatchUp 在面板启动时调用：若开关开启且某 monthly_reset=1 的客户端
// 曾经跑过、但上次月份早于本月（即某月 1 号 00:00 面板未运行、错过了
// 那次重置），则立即补跑一次。上次月份为空（刚开启开关）时不补跑，
// 等下一个月 1 号再执行，避免刚开启就意外清零。开关关闭时不补跑。
func (j *MonthlyResetTrafficJob) CatchUp() {
	// apex73: only catch up on the 1st itself; a panel restart later in
	// the month must not clear traffic mid-month.
	if ShanghaiNow().Day() != 1 {
		return
	}
	if !j.ensureEnabled() {
		return
	}
	j.resetPerClientForMonth(shanghaiThisMonth(), "catch-up", true)
}

// resetPerClientForMonth 清零所有开启了单个客户端每月自动重置的客户端，
// 每个客户端只清自身在该入站的行（上行/下行归零并恢复启用），不改限额/
// 到期时间，不删除。
// 已到期客户端一律忽略（不清零、不恢复启用、不记月份），等续订延长
// 到期时间后，下一次触发时再正常处理。
// 去重（单个客户端每月最多清一次）：
//   - 该行自身 lastDate == 当月 → 跳过；
//   - 补跑模式且该行 lastDate 为空 → 跳过（刚开启，等下一个月 1 号）。
//
// 每次实际清零后单独记一条日志。
func (j *MonthlyResetTrafficJob) resetPerClientForMonth(month, reason string, isCatchUp bool) {
	traffics, err := j.inboundService.GetMonthlyResetClientTraffics()
	if err != nil {
		logger.Warning("per-client monthly auto-reset: get clients failed:", err)
		return
	}
	nowMs := time.Now().Unix() * 1000
	anyReset := false
	for _, traffic := range traffics {
		if traffic == nil {
			continue
		}
		if traffic.MonthlyResetLastDate == month {
			continue
		}
		if isCatchUp && traffic.MonthlyResetLastDate == "" {
			continue
		}
		if traffic.ExpiryTime > 0 && traffic.ExpiryTime <= nowMs {
			continue
		}
		if err := j.inboundService.ResetSingleClientTrafficByInbound(traffic.InboundId, traffic.Email); err != nil {
			logger.Warning("per-client monthly auto-reset: reset client failed:", err)
			continue
		}
		if err := j.inboundService.SetClientMonthlyResetDate(traffic.InboundId, traffic.Email, month); err != nil {
			logger.Warning("per-client monthly auto-reset: save last month failed:", err)
		}
		anyReset = true
		logger.Infof("per-client monthly auto-reset done (%s): inbound id=%d client=%s month=%s", reason, traffic.InboundId, traffic.Email, month)
	}
	if anyReset {
		j.xrayService.SetToNeedRestart()
	}
}
