package job

import (
	"time"

	"x-ui/logger"
	"x-ui/web/service"
)

// v58 (bug 1): 每日凌晨自动重置——只清开启了单个客户端每日重置
// （client_traffics.daily_reset=1）的行，按 (inbound_id, email) 逐行清零
// 并从所属入站扣减（ResetSingleClientTrafficByInbound，同一事务）。
// 全局开关 dailyResetTrafficEnable 只控制“是否执行每日重置任务”本身，
// 不控制清零范围：历史上它曾触发 ResetAllTraffics() +
// ResetAllClientTrafficsSkipExpired() 清全部入站和全部未到期客户端，
// 不看单个客户端开关——这是 bug，已删除（resetForDate 整个函数已删，
// 不再有“清全部”分支）。开关关闭时任务完全不跑，与白天 DB 临时修复
// （开关关闭即停）一致。
//
// 时区：固定北京时间 Asia/Shanghai（time.LoadLocation 显式加载，
// 与面板 timeLocation 设置、服务器系统时区均无关；tzdata 缺失时回退到固定 +08:00）。
// 不改出站流量、流量限额、到期时间，不删除入站或客户端。
// 幂等：以北京时间日期为键，某行 lastDate == 当天时不再重复执行，
// 因此定时任务重复触发或当天内重启面板都不会一天内清零两次。
// 每月重置是独立任务（monthly_reset_traffic_job.go），两者开关、
// 日期键、清零范围完全独立，互不影响。
type DailyResetTrafficJob struct {
	settingService service.SettingService
	inboundService service.InboundService
	xrayService    service.XrayService
}

func NewDailyResetTrafficJob() *DailyResetTrafficJob {
	return new(DailyResetTrafficJob)
}

// ShanghaiNow 返回北京时间当前时间；tzdata 缺失时回退固定 +08:00 时区。
func ShanghaiNow() time.Time {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return time.Now().In(loc)
	}
	return time.Now().In(time.FixedZone("CST", 8*60*60))
}

func shanghaiToday() string {
	return ShanghaiNow().Format("2006-01-02")
}

// ensureEnabled reports whether the daily job should run. apex70 self-heal:
// if the global switch is off but some client already has daily_reset=1
// (enabled before apex70, when toggling a client did not enable the global
// switch), turn the global switch on and run — otherwise those clients
// would silently never reset. With no such client, stay off.
func (j *DailyResetTrafficJob) ensureEnabled() bool {
	enabled, err := j.settingService.GetDailyResetTrafficEnabled()
	if err != nil {
		logger.Warning("daily auto-reset: get toggle failed:", err)
		return false
	}
	if enabled {
		return true
	}
	traffics, err := j.inboundService.GetDailyResetClientTraffics()
	if err != nil {
		logger.Warning("daily auto-reset: get clients failed:", err)
		return false
	}
	if len(traffics) == 0 {
		return false
	}
	if err := j.settingService.SetDailyResetTrafficEnabled(true); err != nil {
		logger.Warning("daily auto-reset: enable global switch failed:", err)
		return false
	}
	logger.Infof("daily auto-reset: global switch was off but %d client(s) have daily reset enabled; turned it on (apex70)", len(traffics))
	return true
}

// Run 由北京时间 00:00 定时任务调用。只清 daily_reset=1 的客户端行；
// 全局开关关但已有客户端开每日重置时自愈打开（apex70，见 ensureEnabled）。
func (j *DailyResetTrafficJob) Run() {
	if !j.ensureEnabled() {
		return
	}
	j.resetPerClientForDate(shanghaiToday(), "scheduled", false)
}

// CatchUp 在面板启动时调用：若开关开启且某 daily_reset=1 的客户端
// 曾经跑过、但上次日期早于今天（即某天 00:00 面板未运行、错过了那次
// 重置），则立即补跑一次。上次日期为空（刚开启开关）时不补跑，
// 等下一个北京时间 00:00 再执行，避免刚开启就意外清零。
// 开关关闭时不补跑。
func (j *DailyResetTrafficJob) CatchUp() {
	if !j.ensureEnabled() {
		return
	}
	// 单个客户端补跑：仅对“曾经跑过、且日期早于今天”的客户端补跑；
	j.resetPerClientForDate(shanghaiToday(), "catch-up", true)
}

// resetPerClientForDate 清零所有开启了单个客户端每日自动重置的客户端，
// 每个客户端只清自身在该入站的行（上行/下行归零并恢复启用），不改限额/
// 到期时间，不删除。
// v36-clientsync：客户端清完后不再单独对齐入站——
// ResetSingleClientTrafficByInbound 已在同一事务里把清掉的量从入站
// 减掉了，所以入站总数自动跟着客户端走。
// 已到期客户端一律忽略（不计入“全部”判定，也不被清零或恢复启用）。
// 去重（单个客户端每天最多清一次）：
//   - 该行自身 lastDate == 当天 → 跳过；
//   - 补跑模式且该行 lastDate 为空 → 跳过（刚开启，等下一个午夜）。
//
// 已到期客户端整行跳过（不清零、不恢复启用、不记日期），等续订延长
// 到期时间后，下一次触发时再正常处理。
//
// 每次实际清零后单独记一条日志。
func (j *DailyResetTrafficJob) resetPerClientForDate(date, reason string, isCatchUp bool) {
	traffics, err := j.inboundService.GetDailyResetClientTraffics()
	if err != nil {
		logger.Warning("per-client daily auto-reset: get clients failed:", err)
		return
	}
	nowMs := time.Now().Unix() * 1000
	anyReset := false
	for _, traffic := range traffics {
		if traffic == nil {
			continue
		}
		if traffic.DailyResetLastDate == date {
			continue
		}
		if isCatchUp && traffic.DailyResetLastDate == "" {
			continue
		}
		if traffic.ExpiryTime > 0 && traffic.ExpiryTime <= nowMs {
			continue
		}
		// v58 (bug 1/2): 只清这一行 (inbound_id, email)，同一 email
		// 在其他入站的行（未开每日重置）不受影响。
		if err := j.inboundService.ResetSingleClientTrafficByInbound(traffic.InboundId, traffic.Email); err != nil {
			logger.Warning("per-client daily auto-reset: reset client failed:", err)
			continue
		}
		if err := j.inboundService.SetClientDailyResetDate(traffic.InboundId, traffic.Email, date); err != nil {
			logger.Warning("per-client daily auto-reset: save last date failed:", err)
		}
		anyReset = true
		logger.Infof("per-client daily auto-reset done (%s): inbound id=%d client=%s date=%s", reason, traffic.InboundId, traffic.Email, date)
	}
	if anyReset {
		j.xrayService.SetToNeedRestart()
	}
}
