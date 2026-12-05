package controller

import (
	"strconv"
	"strings"

	"x-ui/database/model"
	"x-ui/web/service"

	"github.com/gin-gonic/gin"
)

// RealmController Realm 端口转发管理 API
// 说明：本功能为自研实现，不调用、不绕过 Pro 授权校验。
type RealmController struct {
	realmService service.RealmService
}

func NewRealmController(g *gin.RouterGroup) *RealmController {
	a := &RealmController{}
	a.initRouter(g)
	return a
}

func (a *RealmController) initRouter(g *gin.RouterGroup) {
	g.GET("/list", a.listRules)
	g.POST("/add", a.addRule)
	g.POST("/update", a.updateRule)
	g.POST("/del", a.delRule)
	g.POST("/adopt", a.adoptRule)
	g.POST("/delUnmanaged", a.delUnmanagedRule)
	g.POST("/toggle", a.toggleRule)
	g.POST("/install", a.installRealm)
	g.POST("/uninstall", a.uninstallRealm)
	g.POST("/updateRealm", a.updateRealm)
	g.GET("/exportNodes", a.exportRealmNodes)
	g.GET("/exportNode", a.exportRealmNode)
	g.POST("/start", a.startRealm)
	g.POST("/stop", a.stopRealm)
	g.POST("/restart", a.restartRealm)
	g.GET("/config", a.getConfig)
}

// realmIDForm 仅带 ID 的请求体
type realmIDForm struct {
	ID int `json:"id" form:"id"`
}

// realmToggleForm 启用/禁用请求体
type realmToggleForm struct {
	ID     int  `json:"id" form:"id"`
	Enable bool `json:"enable" form:"enable"`
}

func (a *RealmController) listRules(c *gin.Context) {
	status, err := a.realmService.GetStatus()
	if err != nil {
		jsonMsg(c, "获取转发状态失败", err)
		return
	}
	rules, err := a.realmService.ListRulesDisplay()
	if err != nil {
		jsonMsg(c, "获取规则列表失败", err)
		return
	}
	jsonObj(c, gin.H{"status": status, "rules": rules}, nil)
}

func (a *RealmController) addRule(c *gin.Context) {
	rule := &model.RealmRule{}
	if err := c.ShouldBind(rule); err != nil {
		jsonMsg(c, "添加失败：请求数据格式错误", err)
		return
	}
	if err := a.realmService.AddRule(rule); err != nil {
		jsonMsg(c, "添加失败", err)
		return
	}
	jsonMsgObj(c, "添加成功", rule, nil)
}

func (a *RealmController) updateRule(c *gin.Context) {
	rule := &model.RealmRule{}
	if err := c.ShouldBind(rule); err != nil {
		jsonMsg(c, "修改失败：请求数据格式错误", err)
		return
	}
	if err := a.realmService.UpdateRule(rule); err != nil {
		jsonMsg(c, "修改失败", err)
		return
	}
	jsonMsgObj(c, "修改成功", rule, nil)
}

func (a *RealmController) delRule(c *gin.Context) {
	form := &realmIDForm{}
	if err := c.ShouldBind(form); err != nil || form.ID == 0 {
		jsonMsg(c, "删除失败：缺少 ID", err)
		return
	}
	if err := a.realmService.DeleteRule(form.ID); err != nil {
		jsonMsg(c, "删除失败", err)
		return
	}
	jsonMsgObj(c, "删除成功", form.ID, nil)
}

// realmAdoptForm 收编未托管规则请求体（表单字段 + 原监听地址）
type realmAdoptForm struct {
	model.RealmRule
	OldListen string `json:"oldListen" form:"oldListen"`
}

// realmDelUnmanagedForm 删除未托管规则请求体
type realmDelUnmanagedForm struct {
	Listen string `json:"listen" form:"listen"`
}

func (a *RealmController) adoptRule(c *gin.Context) {
	form := &realmAdoptForm{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, "收编失败：请求数据格式错误", err)
		return
	}
	rule := &form.RealmRule
	rule.ID = 0
	if err := a.realmService.AdoptRule(form.OldListen, rule); err != nil {
		jsonMsg(c, "收编失败", err)
		return
	}
	jsonMsgObj(c, "收编成功", rule, nil)
}

func (a *RealmController) delUnmanagedRule(c *gin.Context) {
	form := &realmDelUnmanagedForm{}
	if err := c.ShouldBind(form); err != nil || strings.TrimSpace(form.Listen) == "" {
		jsonMsg(c, "删除失败：缺少监听地址", err)
		return
	}
	if err := a.realmService.DeleteUnmanagedRule(form.Listen); err != nil {
		jsonMsg(c, "删除失败", err)
		return
	}
	jsonMsgObj(c, "删除成功", form.Listen, nil)
}

func (a *RealmController) toggleRule(c *gin.Context) {
	form := &realmToggleForm{}
	if err := c.ShouldBind(form); err != nil || form.ID == 0 {
		jsonMsg(c, "操作失败：缺少 ID", err)
		return
	}
	if err := a.realmService.ToggleRule(form.ID, form.Enable); err != nil {
		jsonMsg(c, "操作失败", err)
		return
	}
	if form.Enable {
		jsonMsgObj(c, "已启用", form.ID, nil)
	} else {
		jsonMsgObj(c, "已禁用", form.ID, nil)
	}
}

func (a *RealmController) installRealm(c *gin.Context) {
	obj, err := a.realmService.InstallRealm()
	if err != nil {
		jsonMsg(c, "安装失败", err)
		return
	}
	jsonMsgObj(c, "安装成功", obj, nil)
}

func (a *RealmController) uninstallRealm(c *gin.Context) {
	if err := a.realmService.UninstallRealm(); err != nil {
		jsonMsg(c, "卸载失败", err)
		return
	}
	jsonMsgObj(c, "卸载成功", nil, nil)
}

func (a *RealmController) updateRealm(c *gin.Context) {
	obj, err := a.realmService.UpdateRealm()
	if err != nil {
		jsonMsg(c, "更新失败", err)
		return
	}
	if updated, _ := obj["updated"].(bool); !updated {
		jsonMsgObj(c, "已是最新版本", obj, nil)
		return
	}
	jsonMsgObj(c, "更新成功", obj, nil)
}

func (a *RealmController) exportRealmNodes(c *gin.Context) {
	obj, err := a.realmService.ExportRealmNodes()
	if err != nil {
		jsonMsg(c, "导出失败", err)
		return
	}
	jsonMsgObj(c, "导出成功", obj, nil)
}

func (a *RealmController) exportRealmNode(c *gin.Context) {
	id, _ := strconv.Atoi(c.Query("id"))
	listen := c.Query("listen")
	if id > 0 {
		obj, err := a.realmService.ExportRealmNode(id)
		if err != nil {
			jsonMsg(c, "导出失败", err)
			return
		}
		jsonMsgObj(c, "导出成功", obj, nil)
		return
	}
	if listen != "" {
		obj, err := a.realmService.ExportRealmNodeByListen(listen)
		if err != nil {
			jsonMsg(c, "导出失败", err)
			return
		}
		jsonMsgObj(c, "导出成功", obj, nil)
		return
	}
	jsonMsg(c, "导出失败：缺少规则 ID 或监听地址", nil)
}

func (a *RealmController) startRealm(c *gin.Context) {
	if err := a.realmService.StartRealm(); err != nil {
		jsonMsg(c, "启动失败", err)
		return
	}
	jsonMsgObj(c, "启动成功", nil, nil)
}

func (a *RealmController) stopRealm(c *gin.Context) {
	if err := a.realmService.StopRealm(); err != nil {
		jsonMsg(c, "停止失败", err)
		return
	}
	jsonMsgObj(c, "停止成功", nil, nil)
}

func (a *RealmController) restartRealm(c *gin.Context) {
	if err := a.realmService.RestartRealm(); err != nil {
		jsonMsg(c, "重启失败", err)
		return
	}
	jsonMsgObj(c, "重启成功", nil, nil)
}

func (a *RealmController) getConfig(c *gin.Context) {
	text, err := a.realmService.GetConfigText()
	if err != nil {
		jsonMsg(c, "获取配置失败", err)
		return
	}
	jsonObj(c, gin.H{"config": text}, nil)
}
