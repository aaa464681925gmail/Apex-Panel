package controller

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"x-ui/database/model"
	"x-ui/web/service"
	"x-ui/web/session"

	"github.com/gin-gonic/gin"
)

type InboundController struct {
	inboundService service.InboundService
	xrayService    service.XrayService
}

func NewInboundController(g *gin.RouterGroup) *InboundController {
	a := &InboundController{}
	a.initRouter(g)
	return a
}

func (a *InboundController) initRouter(g *gin.RouterGroup) {
	g.GET("/list", a.getInbounds)
	g.GET("/get/:id", a.getInbound)
	g.GET("/getClientTraffics/:email", a.getClientTraffics)
	g.GET("/getClientTrafficsById/:id", a.getClientTrafficsById)

	g.POST("/add", a.addInbound)
	g.POST("/del/:id", a.delInbound)
	g.POST("/update/:id", a.updateInbound)
	g.POST("/clientIps/:email", a.getClientIps)
	g.POST("/clearClientIps/:email", a.clearClientIps)
	// M1: 按入站定 scope 的 IP 记录读写。旧的仅 email 路由保留给前端
	// 现有调用与 tgbot（见 service 里的兼容说明）；前端后续应改调
	// 带 :id 的新路由。
	g.POST("/:id/clientIps/:email", a.getClientIpsByInbound)
	g.POST("/:id/clearClientIps/:email", a.clearClientIpsByInbound)
	g.POST("/addClient", a.addInboundClient)
	g.POST("/:id/delClient/:clientId", a.delInboundClient)
	g.POST("/updateClient/:clientId", a.updateInboundClient)
	g.POST("/:id/resetClientTraffic/:email", a.resetClientTraffic)
	// v39: 单个入站的“重置流量”——入站 + 下面全部客户端一起清零，
	// 不再走 updateInbound 只清入站（那会留出入站与客户端之差）。
	g.POST("/:id/resetTraffic", a.resetInboundTraffic)
	g.POST("/resetAllTraffics", a.resetAllTraffics)
	g.POST("/resetAllClientTraffics/:id", a.resetAllClientTraffics)
	// v12: 一键重置所有流量——同时清零入站流量与全部客户端流量（不改现有两个接口）
	g.POST("/resetAllTrafficAndClients", a.resetAllTrafficAndClients)
	g.POST("/delDepletedClients/:id", a.delDepletedClients)
	g.POST("/import", a.importInbound)
	// v12-clientdaily: per-client daily auto-reset toggle. The inbound id
	// is validated against the row and passed down (v58 bug 2: the update
	// is scoped to (inbound_id, email), not email alone).
	g.POST("/:id/client/:email/toggleDailyReset", a.toggleClientDailyReset)
	// v57-monthly: per-client monthly auto-reset toggle, same shape.
	g.POST("/:id/client/:email/toggleMonthlyReset", a.toggleMonthlyReset)
	// apex63: 客户端拖动排序——只重排 settings.clients 顺序写库，不碰 xray。
	g.POST("/:id/reorderClients", a.reorderInboundClients)
	g.POST("/onlines", a.onlines)
	g.POST("/lastOnline", a.lastOnline)
	// H1: 手动改流量必须带入站 id（路由参数），只改 (email, inboundId)
	// 那一行；缺失/非法直接报错，不猜。旧的仅 email 路由已删除。
	g.POST("/updateClientTraffic/:inboundId/:email", a.updateClientTraffic)
	// v15: port-hopping firewall apply/remove. Runs ONLY on explicit user
	// click in the hop-info modal; never on inbound create/update.
	g.POST("/hop", a.hopRule)
}

func (a *InboundController) getInbounds(c *gin.Context) {
	user := session.GetLoginUser(c)
	inbounds, err := a.inboundService.GetInbounds(user.Id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	jsonObj(c, inbounds, nil)
}

func (a *InboundController) getInbound(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "get"), err)
		return
	}
	inbound, err := a.inboundService.GetInbound(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.obtain"), err)
		return
	}
	jsonObj(c, inbound, nil)
}

func (a *InboundController) getClientTraffics(c *gin.Context) {
	email := c.Param("email")
	clientTraffics, err := a.inboundService.GetClientTrafficByEmail(email)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.trafficGetError"), err)
		return
	}
	jsonObj(c, clientTraffics, nil)
}

func (a *InboundController) getClientTrafficsById(c *gin.Context) {
	id := c.Param("id")
	clientTraffics, err := a.inboundService.GetClientTrafficByID(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.trafficGetError"), err)
		return
	}
	jsonObj(c, clientTraffics, nil)
}

func (a *InboundController) addInbound(c *gin.Context) {
	inbound := &model.Inbound{}
	err := c.ShouldBind(inbound)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundCreateSuccess"), err)
		return
	}
	user := session.GetLoginUser(c)
	inbound.UserId = user.Id
	if inbound.Listen == "" || inbound.Listen == "0.0.0.0" || inbound.Listen == "::" || inbound.Listen == "::0" {
		inbound.Tag = fmt.Sprintf("inbound-%v", inbound.Port)
	} else {
		inbound.Tag = fmt.Sprintf("inbound-%v:%v", inbound.Listen, inbound.Port)
	}

	needRestart := false
	inbound, needRestart, err = a.inboundService.AddInbound(inbound)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.inbounds.toasts.inboundCreateSuccess"), inbound, nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
}

func (a *InboundController) delInbound(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundDeleteSuccess"), err)
		return
	}
	needRestart := true
	needRestart, err = a.inboundService.DelInbound(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.inbounds.toasts.inboundDeleteSuccess"), id, nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
}

func (a *InboundController) updateInbound(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	inbound := &model.Inbound{
		Id: id,
	}
	err = c.ShouldBind(inbound)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	needRestart := true
	inbound, needRestart, err = a.inboundService.UpdateInbound(inbound)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsgObj(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), inbound, nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
}

func (a *InboundController) getClientIps(c *gin.Context) {
	email := c.Param("email")

	ips, err := a.inboundService.GetInboundClientIps(email)
	if err != nil || ips == "" {
		jsonObj(c, "No IP Record", nil)
		return
	}

	jsonObj(c, ips, nil)
}

func (a *InboundController) clearClientIps(c *gin.Context) {
	email := c.Param("email")

	err := a.inboundService.ClearClientIps(email)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.updateSuccess"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.logCleanSuccess"), nil)
}

func (a *InboundController) getClientIpsByInbound(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), fmt.Errorf("invalid inbound id"))
		return
	}
	email := c.Param("email")

	ips, err := a.inboundService.GetInboundClientIpsByInbound(email, id)
	if err != nil || ips == "" {
		jsonObj(c, "No IP Record", nil)
		return
	}

	jsonObj(c, ips, nil)
}

func (a *InboundController) clearClientIpsByInbound(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), fmt.Errorf("invalid inbound id"))
		return
	}
	email := c.Param("email")

	err = a.inboundService.ClearClientIpsByInbound(email, id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.updateSuccess"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.logCleanSuccess"), nil)
}

func (a *InboundController) addInboundClient(c *gin.Context) {
	data := &model.Inbound{}
	err := c.ShouldBind(data)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}

	needRestart := true

	needRestart, err = a.inboundService.AddInboundClient(data)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundClientAddSuccess"), nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
}

func (a *InboundController) delInboundClient(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	clientId := c.Param("clientId")

	needRestart := true

	needRestart, err = a.inboundService.DelInboundClient(id, clientId)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundClientDeleteSuccess"), nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
}

func (a *InboundController) updateInboundClient(c *gin.Context) {
	clientId := c.Param("clientId")

	inbound := &model.Inbound{}
	err := c.ShouldBind(inbound)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}

	needRestart := true

	needRestart, err = a.inboundService.UpdateInboundClient(inbound, clientId)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundClientUpdateSuccess"), nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
}

func (a *InboundController) resetClientTraffic(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	email := c.Param("email")

	needRestart, err := a.inboundService.ResetClientTraffic(id, email)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.resetInboundClientTrafficSuccess"), nil)
	if needRestart {
		a.xrayService.SetToNeedRestart()
	}
}

// v39: 单个入站重置流量：入站与下面全部客户端在同一事务里清零。
func (a *InboundController) resetInboundTraffic(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	if err := a.inboundService.ResetSingleInboundTraffic(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	a.xrayService.SetToNeedRestart()
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.resetInboundClientTrafficSuccess"), nil)
}

func (a *InboundController) resetAllTraffics(c *gin.Context) {
	err := a.inboundService.ResetAllTraffics()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	} else {
		a.xrayService.SetToNeedRestart()
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.resetAllTrafficSuccess"), nil)
}

func (a *InboundController) resetAllClientTraffics(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}

	err = a.inboundService.ResetAllClientTraffics(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	} else {
		a.xrayService.SetToNeedRestart()
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.resetAllClientTrafficSuccess"), nil)
}

// v12: 一键重置所有流量：先清零入站上行/下行，再清零全部客户端的上行/下行
// （并恢复启用未到期客户端）。已到期客户端由 ResetAllClientTrafficsSkipExpired
// 处理：流量照样清零（否则入站 0 与客户端残留对不上账，v58 bug 3），
// 但不恢复启用，避免重置复活已到期客户端；原有的两个单独重置接口
// 行为不变。只标记一次 xray 待重启；不改出站流量、流量限额、到期时间，
// 不删除入站或客户端。
func (a *InboundController) resetAllTrafficAndClients(c *gin.Context) {
	if err := a.inboundService.ResetAllTraffics(); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := a.inboundService.ResetAllClientTrafficsSkipExpired(); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	a.xrayService.SetToNeedRestart()
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.resetAllTrafficSuccess"), nil)
}

func (a *InboundController) importInbound(c *gin.Context) {
	inbound := &model.Inbound{}
	err := json.Unmarshal([]byte(c.PostForm("data")), inbound)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	user := session.GetLoginUser(c)
	inbound.Id = 0
	inbound.UserId = user.Id
	if inbound.Listen == "" || inbound.Listen == "0.0.0.0" || inbound.Listen == "::" || inbound.Listen == "::0" {
		inbound.Tag = fmt.Sprintf("inbound-%v", inbound.Port)
	} else {
		inbound.Tag = fmt.Sprintf("inbound-%v:%v", inbound.Listen, inbound.Port)
	}

	for index := range inbound.ClientStats {
		inbound.ClientStats[index].Id = 0
		inbound.ClientStats[index].Enable = true
	}

	needRestart := false
	inbound, needRestart, err = a.inboundService.AddInbound(inbound)
	jsonMsgObj(c, I18nWeb(c, "pages.inbounds.toasts.inboundCreateSuccess"), inbound, err)
	if err == nil && needRestart {
		a.xrayService.SetToNeedRestart()
	}
}

// v12-clientdaily: toggle one client's daily auto-reset. enable is parsed
// from form, query or JSON body, same as the per-inbound toggle.
func (a *InboundController) toggleClientDailyReset(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	email := c.Param("email")
	raw := c.PostForm("enable")
	if raw == "" {
		raw = c.Query("enable")
	}
	if raw == "" {
		var body struct {
			Enable bool `json:"enable"`
		}
		if err := c.ShouldBindJSON(&body); err == nil {
			raw = strconv.FormatBool(body.Enable)
		}
	}
	enable, err := strconv.ParseBool(raw)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// v60-scoped: 按 (email, inbound_id) 精确查行；只按 email 取最近上线
	// 那一行会在同名多入站时取错入站、误报 client not found in inbound。
	traffic, _, err := a.inboundService.GetClientInboundByEmailAndInbound(email, id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if traffic == nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), fmt.Errorf("client not found in inbound: %s", email))
		return
	}
	err = a.inboundService.ToggleClientDailyReset(id, email, enable)
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
}

// v57-monthly: toggle one client's monthly auto-reset (1st of month,
// Beijing 00:00). Same validation/shape as the daily toggle.
func (a *InboundController) toggleMonthlyReset(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	email := c.Param("email")
	raw := c.PostForm("enable")
	if raw == "" {
		raw = c.Query("enable")
	}
	if raw == "" {
		var body struct {
			Enable bool `json:"enable"`
		}
		if err := c.ShouldBindJSON(&body); err == nil {
			raw = strconv.FormatBool(body.Enable)
		}
	}
	enable, err := strconv.ParseBool(raw)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// v60-scoped: 按 (email, inbound_id) 精确查行；只按 email 取最近上线
	// 那一行会在同名多入站时取错入站、误报 client not found in inbound。
	traffic, _, err := a.inboundService.GetClientInboundByEmailAndInbound(email, id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if traffic == nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), fmt.Errorf("client not found in inbound: %s", email))
		return
	}
	err = a.inboundService.ToggleClientMonthlyReset(id, email, enable)
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
}

// apex63: 客户端拖动排序。body 为新顺序的 email 列表，service 按多重集
// 校验后只重排 settings.clients 写库；顺序纯展示，不动 UUID/流量/xray。
func (a *InboundController) reorderInboundClients(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// apex63: 浏览器全局 axios 拦截器把所有 POST 体转成
	// application/x-www-form-urlencoded（Qs.stringify，见
	// web/assets/js/axios-init.js），所以前端发来的是
	// order=3&order=4… 而不是 JSON。ShouldBindJSON 会在首字
	// 符 'o' 处报 invalid character 'o'（浏览器实测复现）。
	// 改用 ShouldBind（按 Content-Type 自动选绑定器）并给
	// 字段加 form 标签，表单与 JSON 两种体都接。
	var body struct {
		Order []string `json:"order" form:"order"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	err = a.inboundService.ReorderInboundClients(id, body.Order)
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
}

func (a *InboundController) delDepletedClients(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}
	err = a.inboundService.DelDepletedClients(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.delDepletedClientsSuccess"), nil)
}

// v17: hopRule is the ONLY hopping endpoint. Old v9/v15 fixed-range
// HopRule(port,action) is gone. Actions: apply, remove, status, update.
// Hop Ports comes from the Hysteria2 form (default 20000-50000);
// a missing range on remove falls back to the state file, then to
// 20000-50000 so old fixed-range rules can still be cleaned up once.
// Apply requires a live HY2 inbound and refuses on firewall conflicts
// or on another HY2 inbound whose port sits inside the hop range.
func (a *InboundController) hopRule(c *gin.Context) {
	rawPort, rawAction, rawRange, rawInterval, rawOldRange := c.PostForm("port"), c.PostForm("action"), c.PostForm("hopRange"), c.PostForm("interval"), c.PostForm("oldRange")
	if rawPort == "" {
		rawPort = c.Query("port")
	}
	if rawAction == "" {
		rawAction = c.Query("action")
	}
	if rawRange == "" {
		rawRange = c.Query("hopRange")
	}
	if rawInterval == "" {
		rawInterval = c.Query("interval")
	}
	if rawPort == "" {
		var body struct {
			Port     int    `json:"port"`
			Action   string `json:"action"`
			HopRange string `json:"hopRange"`
			Interval int    `json:"interval"`
			OldRange string `json:"oldRange"`
		}
		if err := c.ShouldBindJSON(&body); err == nil {
			rawPort, rawAction, rawRange, rawOldRange = strconv.Itoa(body.Port), body.Action, body.HopRange, body.OldRange
			rawInterval = strconv.Itoa(body.Interval)
		}
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		jsonMsg(c, "invalid hop port", fmt.Errorf("port must be 1-65535"))
		return
	}
	action := rawAction
	if action != "apply" && action != "remove" && action != "status" && action != "update" {
		jsonMsg(c, "invalid hop action", fmt.Errorf("action must be apply, remove, status or update"))
		return
	}
	interval := service.DefaultHopInterval
	if rawInterval != "" {
		if v, err := strconv.Atoi(rawInterval); err == nil && v != 0 {
			interval = v
		}
	}
	// Resolve range: explicit > state file > default (migration fallback).
	// v21: the state-file fallback is real now (it was only a comment
	// before): a silent delete-cleanup posts no range, so without this
	// it would remove the wrong default range and leave the applied
	// rule behind.
	hopStart, hopEnd := service.DefaultHopStart, service.DefaultHopEnd
	if rawRange == "" && action == "remove" {
		if sc, ok := service.ReadHopState(port); ok && sc.Start > 0 && sc.End > sc.Start {
			hopStart, hopEnd = sc.Start, sc.End
		}
	}
	if rawRange != "" {
		if s, e, err := service.ParseHopRange(rawRange); err == nil {
			hopStart, hopEnd = s, e
		} else {
			jsonMsg(c, "invalid hop range", err)
			return
		}
	}
	cfg := service.HopConfig{Port: port, Start: hopStart, End: hopEnd, IntervalSec: interval}
	if err := service.ValidateHopConfig(cfg); err != nil {
		jsonMsg(c, "invalid hop config", err)
		return
	}
	if action == "status" {
		st, err := service.CheckHopStatus(cfg)
		if err != nil {
			jsonMsgObj(c, "hop status failed", st, err)
			return
		}
		jsonMsgObj(c, "hop status", st, nil)
		return
	}
	if action == "remove" {
		// Allowed even when the inbound is gone: orphan cleanup.
		res, err := service.HopRemove(cfg)
		if err != nil {
			jsonMsgObj(c, "hop failed", res, err)
			return
		}
		jsonMsgObj(c, "hop ok", res, nil)
		return
	}
	user := session.GetLoginUser(c)
	inbounds, err := a.inboundService.GetInbounds(user.Id)
	if err != nil {
		jsonMsg(c, "somethingWentWrong", err)
		return
	}
	var target *model.Inbound
	for _, ib := range inbounds {
		if ib.Port == port {
			target = ib
		}
	}
	if target == nil {
		jsonMsg(c, "somethingWentWrong", fmt.Errorf("no inbound on port %d", port))
		return
	}
	if string(target.Protocol) != "hysteria" {
		jsonMsg(c, "somethingWentWrong", fmt.Errorf("port %d is not a Hysteria2 inbound", port))
		return
	}
	if action == "apply" {
		var conflicts []string
		for _, ib := range inbounds {
			if ib.Port != port && string(ib.Protocol) == "hysteria" && ib.Port >= hopStart && ib.Port <= hopEnd {
				conflicts = append(conflicts, fmt.Sprintf("%s:%d", ib.Remark, ib.Port))
			}
		}
		if len(conflicts) > 0 {
			jsonMsg(c, "somethingWentWrong", fmt.Errorf("hop range %d-%d would hijack other HY2 inbounds: %s; move them out of range or remove their rules first", hopStart, hopEnd, strings.Join(conflicts, ", ")))
			return
		}
		res, err := service.HopApply(cfg)
		if err != nil {
			jsonMsgObj(c, "hop failed", res, err)
			return
		}
		jsonMsgObj(c, "hop ok", res, nil)
		return
	}
	// update: old range (explicit, else same as new) -> new range.
	oldCfg := cfg
	if rawOldRange != "" {
		if s, e, err := service.ParseHopRange(rawOldRange); err == nil {
			oldCfg = service.HopConfig{Port: port, Start: s, End: e, IntervalSec: interval}
		}
	}
	res, err := service.HopUpdate(oldCfg, cfg)
	if err != nil {
		jsonMsgObj(c, "hop failed", res, err)
		return
	}
	jsonMsgObj(c, "hop ok", res, nil)
}

func (a *InboundController) onlines(c *gin.Context) {
	jsonObj(c, a.inboundService.GetOnlineClients(), nil)
}

func (a *InboundController) lastOnline(c *gin.Context) {
	data, err := a.inboundService.GetClientsLastOnline()
	jsonObj(c, data, err)
}

func (a *InboundController) updateClientTraffic(c *gin.Context) {
	inboundId, err := strconv.Atoi(c.Param("inboundId"))
	if err != nil || inboundId <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), fmt.Errorf("invalid inbound id"))
		return
	}
	email := c.Param("email")

	// Define the request structure for traffic update
	type TrafficUpdateRequest struct {
		Upload   int64 `json:"upload"`
		Download int64 `json:"download"`
	}

	var request TrafficUpdateRequest
	err = c.ShouldBindJSON(&request)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), err)
		return
	}

	err = a.inboundService.UpdateClientTrafficByEmailAndInbound(email, inboundId, request.Upload, request.Download)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}

	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundClientUpdateSuccess"), nil)
}
