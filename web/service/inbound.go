package service

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"x-ui/database"
	"x-ui/database/model"
	"x-ui/logger"
	"x-ui/util/common"
	"x-ui/xray"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type InboundService struct {
	xrayApi   xray.XrayAPI
	tgService TelegramService
}

// 【新增方法】: 用于从外部注入 XrayAPI 实例
func (s *InboundService) SetXrayAPI(api xray.XrayAPI) {
	s.xrayApi = api
}

// 【新增方法】: 用于从外部注入 TelegramService 实例
func (s *InboundService) SetTelegramService(tgService TelegramService) {
	s.tgService = tgService
}

func (s *InboundService) GetInbounds(userId int) ([]*model.Inbound, error) {
	db := database.GetDB()
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Preload("ClientStats").Where("user_id = ?", userId).Find(&inbounds).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return nil, err
	}
	return inbounds, nil
}

func (s *InboundService) GetAllInbounds() ([]*model.Inbound, error) {
	db := database.GetDB()
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Preload("ClientStats").Find(&inbounds).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return nil, err
	}
	return inbounds, nil
}

func (s *InboundService) checkPortExist(listen string, port int, ignoreId int) (bool, error) {
	db := database.GetDB()
	if listen == "" || listen == "0.0.0.0" || listen == "::" || listen == "::0" {
		db = db.Model(model.Inbound{}).Where("port = ?", port)
	} else {
		db = db.Model(model.Inbound{}).
			Where("port = ?", port).
			Where(
				db.Model(model.Inbound{}).Where(
					"listen = ?", listen,
				).Or(
					"listen = \"\"",
				).Or(
					"listen = \"0.0.0.0\"",
				).Or(
					"listen = \"::\"",
				).Or(
					"listen = \"::0\""))
	}
	if ignoreId > 0 {
		db = db.Where("id != ?", ignoreId)
	}
	var count int64
	err := db.Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *InboundService) GetClients(inbound *model.Inbound) ([]model.Client, error) {
	settings := map[string][]model.Client{}
	json.Unmarshal([]byte(inbound.Settings), &settings)
	if settings == nil {
		return nil, fmt.Errorf("setting is null")
	}

	clients := settings["clients"]
	if clients == nil {
		return nil, nil
	}
	return clients, nil
}

func (s *InboundService) getAllEmails() ([]string, error) {
	db := database.GetDB()
	var emails []string
	err := db.Raw(`
		SELECT JSON_EXTRACT(client.value, '$.email')
		FROM inbounds,
			JSON_EACH(JSON_EXTRACT(inbounds.settings, '$.clients')) AS client
		`).Scan(&emails).Error
	if err != nil {
		return nil, err
	}
	return emails, nil
}

// AddInbound adds a new inbound to db
func (s *InboundService) AddInbound(inbound *model.Inbound) (*model.Inbound, bool, error) {
	// 中文注释：检查端口是否已存在
	exist, err := s.checkPortExist(inbound.Listen, inbound.Port, 0)
	if err != nil {
		return inbound, false, err
	}
	if exist {
		return inbound, false, common.NewError("Port already exists:", inbound.Port)
	}

	// 中文注释：获取入站规则中的客户端信息
	clients, err := s.GetClients(inbound)
	if err != nil {
		return inbound, false, err
	}

	// 中文注释：确保客户端设置中包含创建和更新时间戳
	if len(clients) > 0 {
		var settings map[string]any
		if err2 := json.Unmarshal([]byte(inbound.Settings), &settings); err2 == nil && settings != nil {
			now := time.Now().Unix() * 1000
			updatedClients := make([]model.Client, 0, len(clients))
			for _, c := range clients {
				if c.CreatedAt == 0 {
					c.CreatedAt = now
				}
				c.UpdatedAt = now
				updatedClients = append(updatedClients, c)
			}
			settings["clients"] = updatedClients
			if bs, err3 := json.MarshalIndent(settings, "", "  "); err3 == nil {
				inbound.Settings = string(bs)
			} else {
				logger.Debug("Unable to marshal inbound settings with timestamps:", err3)
			}
		} else if err2 != nil {
			logger.Debug("Unable to parse inbound settings for timestamps:", err2)
		}
	}

	// 中文注释：根据不同协议，验证客户端ID/密码是否为空
	for _, client := range clients {
		switch inbound.Protocol {
		case "trojan":
			if client.Password == "" {
				return inbound, false, common.NewError("empty client ID")
			}
		case "hysteria":
			if client.Auth == "" {
				return inbound, false, common.NewError("empty client ID")
			}
		case "shadowsocks":
			if client.Email == "" {
				return inbound, false, common.NewError("empty client ID")
			}
		default:
			if client.ID == "" {
				return inbound, false, common.NewError("empty client ID")
			}
		}
	}

	// =================================================================
	// 中文注释：【新增逻辑】开始：手动计算和分配 ID
	// =================================================================
	// 1. 查询数据库中所有已存在的入站规则的 ID
	var existingIDs []int
	//    使用 Pluck 方法可以更高效地只查询出 id 这一列，而不是整个对象
	if err := database.GetDB().Model(&model.Inbound{}).Pluck("id", &existingIDs).Error; err != nil {
		return inbound, false, err
	}

	// 2. 对所有已存在的 ID 进行升序排序
	sort.Ints(existingIDs)

	// 3. 查找第一个可用的、空缺的 ID
	//    我们从 1 开始作为期望的 ID 进行检查。
	//    例如，如果 ID 列表是 [1, 2, 4, 5]，当 nextID 是 3 时，它在列表中找不到匹配的 id=3，循环就会中断，nextID 就确定为 3。
	//    如果 ID 列表是 [1, 2, 3]，循环结束后 nextID 会是 4。
	nextID := 1
	for _, id := range existingIDs {
		if id == nextID {
			nextID++
		} else {
			// 找到了第一个不连续的空缺
			break
		}
	}

	// 4. 将计算出的可用 ID 赋值给即将创建的入站对象
	inbound.Id = nextID
	// =================================================================
	// 中文注释：【新增逻辑】结束：手动计算和分配 ID
	// =================================================================

	// 中文注释：开始数据库事务
	db := database.GetDB()
	tx := db.Begin()
	defer func() {
		if err == nil {
			// 中文注释：如果没有错误，提交事务
			tx.Commit()
		} else {
			// 中文注释：如果出现错误，回滚事务
			tx.Rollback()
		}
	}()

	// 中文注释：保存入站信息到数据库 (此时 inbound 对象已包含我们手动设置的 ID)
	err = tx.Save(inbound).Error
	if err == nil {
		if len(inbound.ClientStats) == 0 {
			for _, client := range clients {
				s.AddClientStat(tx, inbound.Id, &client)
			}
		}
	} else {
		return inbound, false, err
	}

	// 中文注释：如果入站规则是启用的，则尝试通过 API 热加载到 Xray-core
	needRestart := false
	if inbound.Enable {
		s.xrayApi.Init(p.GetAPIPort())
		inboundJson, err1 := json.MarshalIndent(inbound.GenXrayInboundConfig(), "", "  ")
		if err1 != nil {
			logger.Debug("Unable to marshal inbound config:", err1)
		}

		err1 = s.xrayApi.AddInbound(inboundJson)
		if err1 == nil {
			logger.Debug("New inbound added by api:", inbound.Tag)
		} else {
			// 中文注释：如果 API 调用失败，则标记需要重启面板以应用更改
			logger.Debug("Unable to add inbound by api:", err1)
			needRestart = true
		}
		s.xrayApi.Close()
	}

	// 中文注释：返回创建好的入站对象、是否需要重启以及错误信息
	return inbound, needRestart, err
}

func (s *InboundService) DelInbound(id int) (bool, error) {
	db := database.GetDB()

	var tag string
	needRestart := false
	result := db.Model(model.Inbound{}).Select("tag").Where("id = ? and enable = ?", id, true).First(&tag)
	if result.Error == nil {
		s.xrayApi.Init(p.GetAPIPort())
		err1 := s.xrayApi.DelInbound(tag)
		if err1 == nil {
			logger.Debug("Inbound deleted by api:", tag)
		} else {
			logger.Debug("Unable to delete inbound by api:", err1)
			needRestart = true
		}
		s.xrayApi.Close()
	} else {
		logger.Debug("No enabled inbound founded to removing by api", tag)
	}

	// Delete client traffics of inbounds
	err := db.Where("inbound_id = ?", id).Delete(xray.ClientTraffic{}).Error
	if err != nil {
		return false, err
	}
	inbound, err := s.GetInbound(id)
	if err != nil {
		return false, err
	}
	clients, err := s.GetClients(inbound)
	if err != nil {
		return false, err
	}
	for _, client := range clients {
		err := s.DelClientIPs(db, id, client.Email)
		if err != nil {
			return false, err
		}
	}

	return needRestart, db.Delete(model.Inbound{}, id).Error
}

func (s *InboundService) GetInbound(id int) (*model.Inbound, error) {
	db := database.GetDB()
	inbound := &model.Inbound{}
	err := db.Model(model.Inbound{}).First(inbound, id).Error
	if err != nil {
		return nil, err
	}
	return inbound, nil
}

func (s *InboundService) UpdateInbound(inbound *model.Inbound) (*model.Inbound, bool, error) {
	exist, err := s.checkPortExist(inbound.Listen, inbound.Port, inbound.Id)
	if err != nil {
		return inbound, false, err
	}
	if exist {
		return inbound, false, common.NewError("Port already exists:", inbound.Port)
	}

	oldInbound, err := s.GetInbound(inbound.Id)
	if err != nil {
		return inbound, false, err
	}

	tag := oldInbound.Tag

	db := database.GetDB()
	tx := db.Begin()

	defer func() {
		if err != nil {
			tx.Rollback()
		} else {
			tx.Commit()
		}
	}()

	err = s.updateClientTraffics(tx, oldInbound, inbound)
	if err != nil {
		return inbound, false, err
	}

	// Ensure created_at and updated_at exist in inbound.Settings clients
	{
		var oldSettings map[string]any
		_ = json.Unmarshal([]byte(oldInbound.Settings), &oldSettings)
		emailToCreated := map[string]int64{}
		emailToUpdated := map[string]int64{}
		if oldSettings != nil {
			if oc, ok := oldSettings["clients"].([]any); ok {
				for _, it := range oc {
					if m, ok2 := it.(map[string]any); ok2 {
						if email, ok3 := m["email"].(string); ok3 {
							switch v := m["created_at"].(type) {
							case float64:
								emailToCreated[email] = int64(v)
							case int64:
								emailToCreated[email] = v
							}
							switch v := m["updated_at"].(type) {
							case float64:
								emailToUpdated[email] = int64(v)
							case int64:
								emailToUpdated[email] = v
							}
						}
					}
				}
			}
		}
		var newSettings map[string]any
		if err2 := json.Unmarshal([]byte(inbound.Settings), &newSettings); err2 == nil && newSettings != nil {
			now := time.Now().Unix() * 1000
			if nSlice, ok := newSettings["clients"].([]any); ok {
				for i := range nSlice {
					if m, ok2 := nSlice[i].(map[string]any); ok2 {
						email, _ := m["email"].(string)
						if _, ok3 := m["created_at"]; !ok3 {
							if v, ok4 := emailToCreated[email]; ok4 && v > 0 {
								m["created_at"] = v
							} else {
								m["created_at"] = now
							}
						}
						// Preserve client's updated_at if present; do not bump on parent inbound update
						if _, hasUpdated := m["updated_at"]; !hasUpdated {
							if v, ok4 := emailToUpdated[email]; ok4 && v > 0 {
								m["updated_at"] = v
							}
						}
						nSlice[i] = m
					}
				}
				newSettings["clients"] = nSlice
				if bs, err3 := json.MarshalIndent(newSettings, "", "  "); err3 == nil {
					inbound.Settings = string(bs)
				}
			}
		}
	}

	oldInbound.Up = inbound.Up
	oldInbound.Down = inbound.Down
	oldInbound.Total = inbound.Total
	oldInbound.Remark = inbound.Remark
	oldInbound.Enable = inbound.Enable
	oldInbound.ExpiryTime = inbound.ExpiryTime
	// 中文注释：确保在更新数据时，将前端传来的 deviceLimit 值赋给从数据库中读出的旧对象。
	oldInbound.DeviceLimit = inbound.DeviceLimit
	oldInbound.Listen = inbound.Listen
	oldInbound.Port = inbound.Port
	oldInbound.Protocol = inbound.Protocol
	oldInbound.Settings = inbound.Settings
	oldInbound.StreamSettings = inbound.StreamSettings
	oldInbound.Sniffing = inbound.Sniffing
	if inbound.Listen == "" || inbound.Listen == "0.0.0.0" || inbound.Listen == "::" || inbound.Listen == "::0" {
		oldInbound.Tag = fmt.Sprintf("inbound-%v", inbound.Port)
	} else {
		oldInbound.Tag = fmt.Sprintf("inbound-%v:%v", inbound.Listen, inbound.Port)
	}

	needRestart := false
	s.xrayApi.Init(p.GetAPIPort())
	if s.xrayApi.DelInbound(tag) == nil {
		logger.Debug("Old inbound deleted by api:", tag)
	}
	if inbound.Enable {
		inboundJson, err2 := json.MarshalIndent(oldInbound.GenXrayInboundConfig(), "", "  ")
		if err2 != nil {
			logger.Debug("Unable to marshal updated inbound config:", err2)
			needRestart = true
		} else {
			err2 = s.xrayApi.AddInbound(inboundJson)
			if err2 == nil {
				logger.Debug("Updated inbound added by api:", oldInbound.Tag)
			} else {
				logger.Debug("Unable to update inbound by api:", err2)
				needRestart = true
			}
		}
	}
	s.xrayApi.Close()

	return inbound, needRestart, tx.Save(oldInbound).Error
}

func (s *InboundService) updateClientTraffics(tx *gorm.DB, oldInbound *model.Inbound, newInbound *model.Inbound) error {
	oldClients, err := s.GetClients(oldInbound)
	if err != nil {
		return err
	}
	newClients, err := s.GetClients(newInbound)
	if err != nil {
		return err
	}

	var emailExists bool

	for _, oldClient := range oldClients {
		emailExists = false
		for _, newClient := range newClients {
			if oldClient.Email == newClient.Email {
				emailExists = true
				break
			}
		}
		if !emailExists {
			err = s.DelClientStat(tx, oldInbound.Id, oldClient.Email)
			if err != nil {
				return err
			}
		}
	}
	for _, newClient := range newClients {
		emailExists = false
		for _, oldClient := range oldClients {
			if newClient.Email == oldClient.Email {
				emailExists = true
				break
			}
		}
		if !emailExists {
			err = s.AddClientStat(tx, oldInbound.Id, &newClient)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// clientIdentityKey 返回客户端在某协议下的去重键，与 DelInboundClient /
// UpdateInboundClient 的 client_key 取法一致：vless/vmess 用 id，
// trojan 用 password，hysteria 用 auth，shadowsocks 用 email。
func clientIdentityKey(protocol model.Protocol, c model.Client) string {
	switch protocol {
	case "trojan":
		return c.Password
	case "hysteria":
		return c.Auth
	case "shadowsocks":
		return c.Email
	default:
		return c.ID
	}
}

// checkAddClientDuplicates 查重（M3）：同一入站已有同名 email 则拒绝；
// 同一去重键已存在于任一入站（同协议比对）则拒绝；本批内重复也拒绝。
// 须在“Secure client ID”空值校验之后、settings 落库之前调用。
func (s *InboundService) checkAddClientDuplicates(target *model.Inbound, newClients []model.Client) error {
	existingEmails := make(map[string]struct{})
	if oldList, err := s.GetClients(target); err == nil {
		for _, c := range oldList {
			if c.Email != "" {
				existingEmails[c.Email] = struct{}{}
			}
		}
	}

	existingKeys := make(map[string]struct{})
	allInbounds, err := s.GetAllInbounds()
	if err != nil {
		return err
	}
	for _, inb := range allInbounds {
		list, err := s.GetClients(inb)
		if err != nil || list == nil {
			continue
		}
		for _, c := range list {
			if k := clientIdentityKey(inb.Protocol, c); k != "" {
				existingKeys[string(inb.Protocol)+"\x00"+k] = struct{}{}
			}
		}
	}

	batchEmails := make(map[string]struct{})
	batchKeys := make(map[string]struct{})
	for _, c := range newClients {
		if c.Email != "" {
			if _, ok := existingEmails[c.Email]; ok {
				return common.NewErrorf("client email %s already exists in this inbound", c.Email)
			}
			if _, ok := batchEmails[c.Email]; ok {
				return common.NewErrorf("duplicate client email %s in request", c.Email)
			}
			batchEmails[c.Email] = struct{}{}
		}
		if k := clientIdentityKey(target.Protocol, c); k != "" {
			ck := string(target.Protocol) + "\x00" + k
			if _, ok := existingKeys[ck]; ok {
				return common.NewErrorf("client id already exists in another inbound")
			}
			if _, ok := batchKeys[ck]; ok {
				return common.NewErrorf("duplicate client id in request")
			}
			batchKeys[ck] = struct{}{}
		}
	}
	return nil
}

func (s *InboundService) AddInboundClient(data *model.Inbound) (bool, error) {
	clients, err := s.GetClients(data)
	if err != nil {
		return false, err
	}

	var settings map[string]any
	err = json.Unmarshal([]byte(data.Settings), &settings)
	if err != nil {
		return false, err
	}

	interfaceClients := settings["clients"].([]any)
	// Add timestamps for new clients being appended
	nowTs := time.Now().Unix() * 1000
	for i := range interfaceClients {
		if cm, ok := interfaceClients[i].(map[string]any); ok {
			if _, ok2 := cm["created_at"]; !ok2 {
				cm["created_at"] = nowTs
			}
			cm["updated_at"] = nowTs

			// ↓↓↓↓↓↓  【重要补充】在这里手动确保 SpeedLimit 被写入数据库 ↓↓↓↓↓↓
			// clients[i] 和 interfaceClients[i] 是一一对应的
			// 我们从强类型的 clients[i] 对象中取出 SpeedLimit，赋值给弱类型的 map
			cm["speedLimit"] = clients[i].SpeedLimit // 中文注释: 确保批量添加时，speedLimit 的值也被写入数据库。
			// 中文注释: 超量限速开关与限速值。注意不能像 speedLimit 那样直接从 struct 拷贝，
			// 因为旧数据缺字段时 struct 零值 false 会误关限速（client-guard 默认开）。
			// map 里已有就保留前端显式值，缺失才补默认值（开=true，值=0）。
			if _, ok := cm["quotaThrottle"]; !ok {
				cm["quotaThrottle"] = true
			}
			if _, ok := cm["quotaSpeed"]; !ok {
				cm["quotaSpeed"] = 0
			}

			interfaceClients[i] = cm
		}
	}

	oldInbound, err := s.GetInbound(data.Id)
	if err != nil {
		return false, err
	}

	// Secure client ID
	for _, client := range clients {
		switch oldInbound.Protocol {
		case "trojan":
			if client.Password == "" {
				return false, common.NewError("empty client ID")
			}
		case "hysteria":
			if client.Auth == "" {
				return false, common.NewError("empty client ID")
			}
		case "shadowsocks":
			if client.Email == "" {
				return false, common.NewError("empty client ID")
			}
		default:
			if client.ID == "" {
				return false, common.NewError("empty client ID")
			}
		}
	}

	var oldSettings map[string]any
	err = json.Unmarshal([]byte(oldInbound.Settings), &oldSettings)
	if err != nil {
		return false, err
	}

	// 方案4验证时发现的既有 bug：clients 为 null 的入站（如 RN 入站 3）
	// 在此直接断言会 panic，面板表现为 500。comma-ok 后空入站从空列表追加。
	oldClients, _ := oldSettings["clients"].([]any)

	// M3: 查重——同入站已有同名 email、或同一去重键（UUID/password/
	// auth）已存在于任一入站，一律拒绝，避免 settings 里出现同名多条
	// 而 traffics 只有一行（删时变僵尸，见 H5）。
	if err := s.checkAddClientDuplicates(oldInbound, clients); err != nil {
		return false, err
	}

	oldClients = append(oldClients, interfaceClients...)

	oldSettings["clients"] = oldClients

	newSettings, err := json.MarshalIndent(oldSettings, "", "  ")
	if err != nil {
		return false, err
	}

	oldInbound.Settings = string(newSettings)

	db := database.GetDB()
	tx := db.Begin()

	defer func() {
		if err != nil {
			tx.Rollback()
		} else {
			tx.Commit()
		}
	}()

	needRestart := false
	s.xrayApi.Init(p.GetAPIPort())
	for _, client := range clients {
		if len(client.Email) > 0 {
			s.AddClientStat(tx, data.Id, &client)
			if client.Enable {
				cipher := ""
				if oldInbound.Protocol == "shadowsocks" {
					cipher = oldSettings["method"].(string)
				}

				// 中文注释: 在这里为 API 调用添加 speedLimit 参数。
				// 方案3：交给 xray 的邮箱带入站后缀（见 xray.XrayEmail），
				// 库里存的仍是原邮箱。
				clientMap := map[string]any{
					"email":    xray.XrayEmail(oldInbound.Id, client.Email),
					"id":       client.ID,
					"security": client.Security,
					"flow":     client.Flow,
					"password": client.Password,
					"auth":     client.Auth,
					"cipher":   cipher,

					// Xray-core 会将这个值作为 level，然后去 policy 中寻找对应的限速策略。
					"level": client.SpeedLimit,
				}
				err1 := s.xrayApi.AddUser(string(oldInbound.Protocol), oldInbound.Tag, clientMap)

				if err1 == nil {
					logger.Debug("Client added by api:", client.Email)
				} else {
					logger.Debug("Error in adding client by api:", err1)
					needRestart = true
				}
			}
		} else {
			needRestart = true
		}
	}
	s.xrayApi.Close()

	return needRestart, tx.Save(oldInbound).Error
}

func (s *InboundService) DelInboundClient(inboundId int, clientId string) (bool, error) {
	oldInbound, err := s.GetInbound(inboundId)
	if err != nil {
		logger.Error("Load Old Data Error")
		return false, err
	}
	var settings map[string]any
	err = json.Unmarshal([]byte(oldInbound.Settings), &settings)
	if err != nil {
		return false, err
	}

	email := ""
	client_key := "id"
	if oldInbound.Protocol == "trojan" {
		client_key = "password"
	}
	if oldInbound.Protocol == "shadowsocks" {
		client_key = "email"
	}

	// M5: clients 为 null 或元素类型不对时不再直接断言 panic，
	// 统一走 comma-ok；取不到客户端列表即明确报错。
	interfaceClients, ok := settings["clients"].([]any)
	if !ok {
		return false, common.NewError("no clients in inbound settings")
	}
	var newClients []any
	needApiDel := false
	removed := false
	for _, client := range interfaceClients {
		c, ok := client.(map[string]any)
		if !ok {
			// 非 map 元素原样保留，不因此丢数据。
			newClients = append(newClients, client)
			continue
		}
		c_id, _ := c[client_key].(string)
		// H5: 只删第一条匹配项。旧版删掉全部匹配项，但 traffics 行
		// 与 xray 用户是按 (inbound, email) 共享的，删光后幸存的
		// 同名条目变僵尸（settings 里有、无 traffics 行、无 xray 用户）。
		if !removed && c_id == clientId {
			email, _ = c["email"].(string)
			needApiDel, _ = c["enable"].(bool)
			removed = true
			continue
		}
		newClients = append(newClients, client)
	}

	if !removed {
		return false, common.NewError("client not found in inbound")
	}

	if len(newClients) == 0 {
		return false, common.NewError("no client remained in Inbound")
	}

	// H5: 删完如 settings 里仍有同名客户端，共享的 traffics 行与 xray
	// 用户属于幸存者，一律保留，不删行、不调 API。
	survivor := false
	if email != "" {
		for _, client := range newClients {
			if cm, ok := client.(map[string]any); ok {
				if em, _ := cm["email"].(string); em == email {
					survivor = true
					break
				}
			}
		}
	}

	settings["clients"] = newClients
	newSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return false, err
	}

	oldInbound.Settings = string(newSettings)

	db := database.GetDB()
	tx := db.Begin()

	defer func() {
		if err != nil {
			tx.Rollback()
		} else {
			tx.Commit()
		}
	}()

	needRestart := false
	if len(email) > 0 && !survivor {
		// M1: 只删本入站的 IP 记录行（后缀键 email#inboundId），
		// 不动该 email 在其他入站的行。
		err = s.DelClientIPs(tx, oldInbound.Id, email)
		if err != nil {
			logger.Error("Error in delete client IPs")
			return false, err
		}
		// H5: traffics 行缺失（已被清掉/从未建行）不是致命错误——
		// 旧版在此 First 查不到行就提前 return，settings 落不了库，
		// 被删的客户端永久留在 settings 里。行不存在时按未超量处理，
		// 继续删行与调 API，settings 一定落库。
		notDepleted := true
		err = tx.Model(xray.ClientTraffic{}).Select("enable").Where("inbound_id = ? AND email = ?", oldInbound.Id, email).First(&notDepleted).Error
		if err != nil {
			if err == gorm.ErrRecordNotFound {
				logger.Warningf("ClientTraffic row not found for inbound %d email %s, continue deleting client", oldInbound.Id, email)
				notDepleted = true
				err = nil
			} else {
				logger.Error("Get stats error")
				return false, err
			}
		}
		err = s.DelClientStat(tx, oldInbound.Id, email)
		if err != nil {
			logger.Error("Delete stats Data Error")
			return false, err
		}
		if needApiDel && notDepleted {
			s.xrayApi.Init(p.GetAPIPort())
			// 方案3：xray 里的用户邮箱带入站后缀，删用户须用带后缀的邮箱。
			liveEmail := xray.XrayEmail(oldInbound.Id, email)
			err1 := s.xrayApi.RemoveUser(oldInbound.Tag, liveEmail)
			if err1 == nil {
				logger.Debug("Client deleted by api:", email)
				needRestart = false
			} else {
				if strings.Contains(err1.Error(), fmt.Sprintf("User %s not found.", liveEmail)) {
					logger.Debug("User is already deleted. Nothing to do more...")
				} else {
					logger.Debug("Error in deleting client by api:", err1)
					needRestart = true
				}
			}
			s.xrayApi.Close()
		}
	}
	// err 须赋给外层变量（不用 :=），defer 靠它决定回滚还是提交；
	// Save 失败必须回滚，不能把已删的 IPs/traffics 行提交上去。
	if err = tx.Save(oldInbound).Error; err != nil {
		return false, err
	}
	return needRestart, nil
}

func (s *InboundService) UpdateInboundClient(data *model.Inbound, clientId string) (bool, error) {
	clients, err := s.GetClients(data)
	if err != nil {
		return false, err
	}

	var settings map[string]any
	err = json.Unmarshal([]byte(data.Settings), &settings)
	if err != nil {
		return false, err
	}

	interfaceClients := settings["clients"].([]any)

	oldInbound, err := s.GetInbound(data.Id)
	if err != nil {
		return false, err
	}

	oldClients, err := s.GetClients(oldInbound)
	if err != nil {
		return false, err
	}

	oldEmail := ""
	newClientId := ""
	clientIndex := -1
	for index, oldClient := range oldClients {
		oldClientId := ""
		switch oldInbound.Protocol {
		case "trojan":
			oldClientId = oldClient.Password
			newClientId = clients[0].Password
		case "hysteria":
			oldClientId = oldClient.Auth
			newClientId = clients[0].Auth
		case "shadowsocks":
			oldClientId = oldClient.Email
			newClientId = clients[0].Email
		default:
			oldClientId = oldClient.ID
			newClientId = clients[0].ID
		}
		if clientId == oldClientId {
			oldEmail = oldClient.Email
			clientIndex = index
			break
		}
	}

	// Validate new client ID
	if newClientId == "" || clientIndex == -1 {
		return false, common.NewError("empty client ID")
	}

	var oldSettings map[string]any
	err = json.Unmarshal([]byte(oldInbound.Settings), &oldSettings)
	if err != nil {
		return false, err
	}
	settingsClients := oldSettings["clients"].([]any)
	// Preserve created_at and set updated_at for the replacing client
	var preservedCreated any
	if clientIndex >= 0 && clientIndex < len(settingsClients) {
		if oldMap, ok := settingsClients[clientIndex].(map[string]any); ok {
			if v, ok2 := oldMap["created_at"]; ok2 {
				preservedCreated = v
			}
		}
	}
	if len(interfaceClients) > 0 {
		if newMap, ok := interfaceClients[0].(map[string]any); ok {
			if preservedCreated == nil {
				preservedCreated = time.Now().Unix() * 1000
			}
			newMap["created_at"] = preservedCreated
			newMap["updated_at"] = time.Now().Unix() * 1000

			// ↓↓↓↓↓↓  【重要补充】在这里手动确保 SpeedLimit 被写入数据库 ↓↓↓↓↓↓
			// clients[0] 是从请求中解码出来的强类型对象，它的 SpeedLimit 字段是有值的。
			// 我们把它手动赋值给即将用于保存的 newMap。
			newMap["speedLimit"] = clients[0].SpeedLimit // 中文注释：确保将 speedLimit 的值写入将要保存到数据库的 map 中。
			// 中文注释: 超量限速开关与限速值。不能直接从 struct 拷贝（旧数据缺字段时 struct 零值
			// false 会误关限速）；map 里已有就保留前端显式值，缺失才补默认值（开=true，值=0）。
			if _, ok := newMap["quotaThrottle"]; !ok {
				newMap["quotaThrottle"] = true
			}
			if _, ok := newMap["quotaSpeed"]; !ok {
				newMap["quotaSpeed"] = 0
			}

			interfaceClients[0] = newMap
		}
	}
	settingsClients[clientIndex] = interfaceClients[0]
	oldSettings["clients"] = settingsClients

	newSettings, err := json.MarshalIndent(oldSettings, "", "  ")
	if err != nil {
		return false, err
	}

	oldInbound.Settings = string(newSettings)
	db := database.GetDB()
	tx := db.Begin()

	defer func() {
		if err != nil {
			tx.Rollback()
		} else {
			tx.Commit()
		}
	}()

	if len(clients[0].Email) > 0 {
		if len(oldEmail) > 0 {
			err = s.UpdateClientStat(tx, data.Id, oldEmail, &clients[0])
			if err != nil {
				return false, err
			}
			err = s.UpdateClientIPs(tx, data.Id, oldEmail, clients[0].Email)
			if err != nil {
				return false, err
			}
		} else {
			s.AddClientStat(tx, data.Id, &clients[0])
		}
	} else {
		err = s.DelClientStat(tx, data.Id, oldEmail)
		if err != nil {
			return false, err
		}
		err = s.DelClientIPs(tx, data.Id, oldEmail)
		if err != nil {
			return false, err
		}
	}
	needRestart := false
	if len(oldEmail) > 0 {
		s.xrayApi.Init(p.GetAPIPort())
		if oldClients[clientIndex].Enable {
			// 方案3：xray 里的用户邮箱带入站后缀，删用户须用带后缀的邮箱。
			liveEmail := xray.XrayEmail(oldInbound.Id, oldEmail)
			err1 := s.xrayApi.RemoveUser(oldInbound.Tag, liveEmail)
			if err1 == nil {
				logger.Debug("Old client deleted by api:", oldEmail)
			} else {
				if strings.Contains(err1.Error(), fmt.Sprintf("User %s not found.", liveEmail)) {
					logger.Debug("User is already deleted. Nothing to do more...")
				} else {
					logger.Debug("Error in deleting client by api:", err1)
					needRestart = true
				}
			}
		}
		if clients[0].Enable {
			cipher := ""
			if oldInbound.Protocol == "shadowsocks" {
				cipher = oldSettings["method"].(string)
			}

			// 中文注释: 同样，在更新用户时，也必须把新的 speedLimit 值通过 API 传给 Xray-core。
			// 方案3：交给 xray 的邮箱带入站后缀（见 xray.XrayEmail）。
			clientMap := map[string]any{
				"email":    xray.XrayEmail(oldInbound.Id, clients[0].Email),
				"id":       clients[0].ID,
				"security": clients[0].Security,
				"flow":     clients[0].Flow,
				"password": clients[0].Password,
				"cipher":   cipher,

				"level": clients[0].SpeedLimit,
			}
			err1 := s.xrayApi.AddUser(string(oldInbound.Protocol), oldInbound.Tag, clientMap)

			if err1 == nil {
				logger.Debug("Client edited by api:", clients[0].Email)
			} else {
				logger.Debug("Error in adding client by api:", err1)
				needRestart = true
			}
		}
		s.xrayApi.Close()
	} else {
		logger.Debug("Client old email not found")
		needRestart = true
	}
	return needRestart, tx.Save(oldInbound).Error
}

// 方案3：复制一份客户端 map 并把 email 换成带入站后缀的 xray 邮箱，
// 供 xray API 调用（AddUser）；原 map（要写回库里的 settings）不动。
// 库里永远存原邮箱，只有交给 xray 的那一份带后缀。
func withXrayEmail(client map[string]any, inboundId int) map[string]any {
	m := make(map[string]any, len(client)+1)
	for k, v := range client {
		m[k] = v
	}
	if em, _ := m["email"].(string); em != "" {
		m["email"] = xray.XrayEmail(inboundId, em)
	}
	return m
}

// v69: 入站 up/down 以名下客户端合计为准（见 reconcileInboundTraffic），
// 每次同步后强制 入站 == 名下客户端之和。客户端行只记归属可靠的增量；
// 归属不可靠时不猜客户端行，未归属残差只进 all_time（终身累计），
// 不再留在入站 up/down 里累积漂移。
func (s *InboundService) AddTraffic(inboundTraffics []*xray.Traffic, clientTraffics []*xray.ClientTraffic) (error, bool) {
	var err error
	db := database.GetDB()
	tx := db.Begin()

	defer func() {
		if err != nil {
			tx.Rollback()
		} else {
			tx.Commit()
		}
	}()
	perInbound, err := s.addClientTraffic(tx, clientTraffics)
	if err != nil {
		return err, false
	}
	err = s.addInboundTraffic(tx, inboundTraffics, perInbound)
	if err != nil {
		return err, false
	}
	err = s.reconcileInboundTraffic(tx)
	if err != nil {
		return err, false
	}

	needRestart0, count, err := s.autoRenewClients(tx)
	if err != nil {
		logger.Warning("Error in renew clients:", err)
	} else if count > 0 {
		logger.Debugf("%v clients renewed", count)
	}

	needRestart1, count, err := s.disableInvalidClients(tx)
	if err != nil {
		logger.Warning("Error in disabling invalid clients:", err)
	} else if count > 0 {
		logger.Debugf("%v clients disabled", count)
	}

	needRestart2, count, err := s.disableInvalidInbounds(tx)
	if err != nil {
		logger.Warning("Error in disabling invalid inbounds:", err)
	} else if count > 0 {
		logger.Debugf("%v inbounds disabled", count)
	}
	return nil, (needRestart0 || needRestart1 || needRestart2)
}

// v69: xray 入站增量只用于 all_time（终身累计，含未归属流量）。
// 入站 up/down 先按 xray 增量累加、随后由 reconcileInboundTraffic
// 强制对齐名下客户端合计，所以 up/down 最终以客户端合计为准，
// 未归属残差不再留在入站一级累积（v58 设计已废弃：残差只增不减，
// 入站永远比客户端合计大，用户要求两者对得上）。
func (s *InboundService) addInboundTraffic(tx *gorm.DB, traffics []*xray.Traffic, perInbound map[int]inboundTrafficDelta) error {
	covered := make(map[int]bool, len(traffics))
	for _, traffic := range traffics {
		if !traffic.IsInbound {
			continue
		}
		// v58 回归加固：DB 总量永不被更小的值覆盖。xray 计数只应是非负
		// 增量；负增量说明取数异常，直接跳过并记日志，绝不扣减 DB。
		// （xray 重启本身只会让增量变小、不会变负，正常重启已由增量
		// 累加正确处理；这里防的是异常数据导致 DB 总量倒退。）
		if traffic.Up < 0 || traffic.Down < 0 {
			logger.Warningf("v58-traffic: inbound %s negative delta up=%d down=%d ignored, DB totals preserved", traffic.Tag, traffic.Up, traffic.Down)
			continue
		}
		var inbound model.Inbound
		if err := tx.Model(&model.Inbound{}).Where("tag = ?", traffic.Tag).First(&inbound).Error; err != nil {
			continue
		}
		covered[inbound.Id] = true
		if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Updates(map[string]any{
			"up":       gorm.Expr("up + ?", traffic.Up),
			"down":     gorm.Expr("down + ?", traffic.Down),
			"all_time": gorm.Expr("COALESCE(all_time, 0) + ?", traffic.Up+traffic.Down),
		}).Error; err != nil {
			return err
		}
		// 残差仅记日志：xray 入站量 − 已归属到该入站的客户端增量。
		// 残差 > 0 说明有流量没归属到客户端行（只记在入站一级）；
		// 残差 < 0 说明归属把别的入站的量记到了该入站的客户端行。
		if d, ok := perInbound[inbound.Id]; ok {
			if rUp := traffic.Up - d.up; rUp != 0 {
				logger.Debugf("v58-traffic: inbound %d unattributed residual up=%d (xray=%d attributed=%d)", inbound.Id, rUp, traffic.Up, d.up)
			}
			if rDown := traffic.Down - d.down; rDown != 0 {
				logger.Debugf("v58-traffic: inbound %d unattributed residual down=%d (xray=%d attributed=%d)", inbound.Id, rDown, traffic.Down, d.down)
			}
		}
	}
	// xray 没有该入站的统计条目、但客户端行确实记了增量时（极少见，
	// 如入站 tag 刚改过），把归属增量同步记入站，保证同一笔增量两边
	// 都有，不丢数；此时入站与名下客户端之和仍一致。
	for inboundId, d := range perInbound {
		if covered[inboundId] || (d.up == 0 && d.down == 0) {
			continue
		}
		if err := tx.Model(&model.Inbound{}).Where("id = ?", inboundId).Updates(map[string]any{
			"up":   gorm.Expr("up + ?", d.up),
			"down": gorm.Expr("down + ?", d.down),
		}).Error; err != nil {
			return err
		}
	}
	return nil
}

// v69: 把每个入站的 up/down 强制对齐名下 client_traffics 合计。
// 升级后第一个同步周期即消除历史漂移（无需数据迁移）；之后每周期
// 强制相等，未归属残差不再累积。all_time 不动（终身累计仍含未
// 归属流量）。无客户端行的入站 up/down 归零。入站 Total 限额此后
// 按客户端合计判定（disableInvalidInbounds 在本函数之后运行）。
func (s *InboundService) reconcileInboundTraffic(tx *gorm.DB) error {
	var inbounds []model.Inbound
	if err := tx.Model(&model.Inbound{}).Select("id", "up", "down").Find(&inbounds).Error; err != nil {
		return err
	}
	type sumRow struct {
		InboundId int
		Up        int64
		Down      int64
	}
	var sums []sumRow
	if err := tx.Table("client_traffics").
		Select("inbound_id, COALESCE(SUM(up),0) AS up, COALESCE(SUM(down),0) AS down").
		Group("inbound_id").Scan(&sums).Error; err != nil {
		return err
	}
	byInbound := make(map[int]sumRow, len(sums))
	for _, r := range sums {
		byInbound[r.InboundId] = r
	}
	for _, inb := range inbounds {
		want := byInbound[inb.Id] // 无客户端行时零值
		if inb.Up == want.Up && inb.Down == want.Down {
			continue
		}
		if err := tx.Model(&model.Inbound{}).Where("id = ?", inb.Id).Updates(map[string]any{
			"up":   want.Up,
			"down": want.Down,
		}).Error; err != nil {
			return err
		}
		logger.Debugf("v69-reconcile: inbound %d up %d->%d down %d->%d (aligned to client sum)", inb.Id, inb.Up, want.Up, inb.Down, want.Down)
	}
	return nil
}

// v56-perinbound: 归属到某入站的客户端流量增量之和。
type inboundTrafficDelta struct {
	up   int64
	down int64
}

// v56-perinbound: 10 秒同步用的归属索引。
type inboundClientIndex struct {
	emailToInbounds  map[string][]int                // email -> 包含它的入站 id（升序）
	tagToInbound     map[string]int                  // 入站 tag -> 入站 id
	clientsByInbound map[int]map[string]model.Client // 入站 id -> email -> 客户端设置
}

// buildInboundClientIndex 从入站设置构建归属索引。
func (s *InboundService) buildInboundClientIndex(tx *gorm.DB) (*inboundClientIndex, error) {
	var inbounds []*model.Inbound
	if err := tx.Model(model.Inbound{}).Select("id", "tag", "settings").Find(&inbounds).Error; err != nil {
		return nil, err
	}
	idx := &inboundClientIndex{
		emailToInbounds:  make(map[string][]int),
		tagToInbound:     make(map[string]int),
		clientsByInbound: make(map[int]map[string]model.Client),
	}
	for _, inb := range inbounds {
		idx.tagToInbound[inb.Tag] = inb.Id
		clients, err := s.GetClients(inb)
		if err != nil {
			continue
		}
		m := make(map[string]model.Client, len(clients))
		for _, c := range clients {
			if c.Email == "" {
				continue
			}
			m[c.Email] = c
			idx.emailToInbounds[c.Email] = append(idx.emailToInbounds[c.Email], inb.Id)
		}
		idx.clientsByInbound[inb.Id] = m
	}
	for _, ids := range idx.emailToInbounds {
		sort.Ints(ids)
	}
	return idx, nil
}

// resolveTrafficInbound 决定某 email 的本次流量增量归属到哪个入站。
// candidates 为该 email 所在的入站 id 列表（升序）。单入站直接归属；
// 多入站优先用 access log 里该 email 最后一次出现的入站 tag；再回退到
// 该 email 现有行的入站（粘性归属：已在某入站有行的客户端默认还走该
// 入站）。
// v58 (bug 7): 删掉“取最小 id”的猜测回退——没有 last-seen、也没有现有
// 行时返回 0（无法归属），调用方只把这笔增量留在入站一级（xray 入站
// 统计为准），绝不猜一个入站记到客户端行。猜错入站比不归属危害更大：
// 错的入站客户端会虚增、对的入站会漏记，且限额/到期判定会跟着错。
func resolveTrafficInbound(candidates []int, tagToInbound map[string]int, lastSeenTag string, existingInboundId int) int {
	if len(candidates) == 0 {
		return 0
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	if lastSeenTag != "" {
		if id, ok := tagToInbound[lastSeenTag]; ok {
			for _, c := range candidates {
				if c == id {
					return id
				}
			}
		}
	}
	for _, c := range candidates {
		if c == existingInboundId {
			return c
		}
	}
	return 0
}

// v56-perinbound: 10 秒同步。xray 的用户统计是按 email 全局的，同一
// email 挂在多个入站上时，必须把本次增量归属到 exactly 一个 (入站, email)
// 行，否则入站永远对不上名下客户端之和。
// 方案3：xray 邮箱带入站后缀（email#入站 id）时，后缀本身就是归属，
// 直接记到该入站的原邮箱行，不再猜；无后缀（老数据）时才走
// resolveTrafficInbound（last-seen/粘性回退）。归属规则见函数内注释。
// 返回每入站的客户端增量之和，供 AddTraffic 推导入站 up/down。
// 行不存在时按需创建（限额/到期/重置从目标入站的客户端设置复制），
// 保证任何字节都不丢失。只更新本任务拥有的字段（同 apex33 的教训，
// 不整行 Save），且一律按 (inbound_id, email) 定位行。
func (s *InboundService) addClientTraffic(tx *gorm.DB, traffics []*xray.ClientTraffic) (map[int]inboundTrafficDelta, error) {
	perInbound := make(map[int]inboundTrafficDelta)
	if len(traffics) == 0 {
		// Empty onlineUsers
		if p != nil {
			p.SetOnlineClients(nil)
		}
		return perInbound, nil
	}

	var onlineClients []string

	// 方案3：xray 邮箱可能带入站后缀（email#入站 id），预加载客户端行
	// 时用原邮箱查库——后缀版与原版都放进 IN 列表（原邮箱本身含
	// "#数字" 时两个都要，避免漏行后误建重复行）。
	emails := make([]string, 0, len(traffics)*2)
	for _, traffic := range traffics {
		emails = append(emails, traffic.Email)
		if s := xray.StripXrayEmailSuffix(traffic.Email); s != traffic.Email {
			emails = append(emails, s)
		}
	}

	// 归属索引：email 在哪些入站、tag 到入站 id、各入站的客户端设置。
	idx, err := s.buildInboundClientIndex(tx)
	if err != nil {
		return nil, err
	}

	dbClientTraffics := make([]*xray.ClientTraffic, 0, len(traffics))
	err = tx.Model(xray.ClientTraffic{}).Where("email IN (?)", emails).Find(&dbClientTraffics).Error
	if err != nil {
		return nil, err
	}

	dbClientTraffics, err = s.adjustTraffics(tx, dbClientTraffics)
	if err != nil {
		return nil, err
	}

	type rowKey struct {
		inboundId int
		email     string
	}
	rowByKey := make(map[rowKey]*xray.ClientTraffic, len(dbClientTraffics))
	for _, r := range dbClientTraffics {
		rowByKey[rowKey{r.InboundId, r.Email}] = r
	}

	for _, traffic := range traffics {
		if traffic.Up == 0 && traffic.Down == 0 {
			continue
		}
		// v58 回归加固：DB 总量永不被更小的值覆盖。负增量说明取数异常，
		// 直接跳过并记日志，绝不扣减客户端行（与入站侧同理）。
		if traffic.Up < 0 || traffic.Down < 0 {
			logger.Warningf("v58-traffic: user %s negative delta up=%d down=%d ignored, DB totals preserved", traffic.Email, traffic.Up, traffic.Down)
			continue
		}
		// 方案3：xray 邮箱带入站后缀（email#入站 id）时直接归属，
		// 不再猜；后缀须在归属索引里真实存在才认（防原邮箱本身含
		// "#数字" 的误解析）。无后缀（老数据）时走原有 last-seen/
		// 粘性回退。
		origEmail := traffic.Email
		target := 0
		if em, iid, ok := xray.SplitXrayEmail(traffic.Email); ok {
			if _, exists := idx.clientsByInbound[iid][em]; exists {
				origEmail = em
				target = iid
			}
		}
		if target <= 0 {
			candidates := idx.emailToInbounds[origEmail]
			if len(candidates) == 0 {
				logger.Warningf("v56-perinbound: 用户 %s 不在任何入站中，%d/%d 字节无法归属，已跳过", origEmail, traffic.Up, traffic.Down)
				continue
			}
			existingInboundId := 0
			for _, r := range dbClientTraffics {
				if r.Email == origEmail {
					existingInboundId = r.InboundId
					break
				}
			}
			target = resolveTrafficInbound(candidates, idx.tagToInbound, LastSeenInboundTag(origEmail), existingInboundId)
			if target <= 0 {
				// v58 (bug 7): 无法可靠归属时不记客户端行，只留入站一级
				// （addInboundTraffic 按 xray 入站统计记入站总量），字节不丢。
				logger.Warningf("v58-traffic: 用户 %s 在多个入站、无可靠归属信号，%d/%d 字节只记入站、不记客户端行", origEmail, traffic.Up, traffic.Down)
				continue
			}
		}
		key := rowKey{target, origEmail}
		row, ok := rowByKey[key]
		if !ok {
			// 按需建行：限额/到期/重置从目标入站的客户端设置复制。
			// 行里存原邮箱（剥后缀），与面板显示、订阅、guard 一致。
			row = &xray.ClientTraffic{InboundId: target, Email: origEmail, Enable: true}
			if c, ok := idx.clientsByInbound[target][origEmail]; ok {
				row.Total = c.TotalGB
				row.ExpiryTime = c.ExpiryTime
				row.Reset = c.Reset
			}
			if err := tx.Create(row).Error; err != nil {
				logger.Warning("v56-perinbound: 创建客户端行失败 ", err)
				continue
			}
			rowByKey[key] = row
			dbClientTraffics = append(dbClientTraffics, row)
		}
		// 流量倍率：按该客户端设置把本次增量 × 倍率后再计入 client_traffics
		// （库里存的就是乘过倍率的数，面板显示、超量判定、guard、
		// Subscription-Userinfo 全部自动用乘过的值）。只影响之后新产生
		// 的流量，不追溯改历史累计。倍率缺失/<=0 按 1 处理。
		mult := 1.0
		if c, ok := idx.clientsByInbound[target][origEmail]; ok && c.TrafficMultiplier > 0 {
			mult = c.TrafficMultiplier
		}
		upDelta, downDelta := traffic.Up, traffic.Down
		if mult != 1 {
			upDelta = int64(math.Round(float64(traffic.Up) * mult))
			downDelta = int64(math.Round(float64(traffic.Down) * mult))
		}
		row.Up += upDelta
		row.Down += downDelta
		// all_time 是终身实际流量，与入站 all_time 同口径（未乘倍率）；
		// 倍率只影响计费的 up/down。旧写法把乘过倍率的增量记进
		// all_time，倍率 2 的客户端终身量会虚增一倍、与入站对不上。
		row.AllTime += traffic.Up + traffic.Down
		row.LastOnline = time.Now().UnixMilli()
		// 在线列表用原邮箱（剥后缀），前端与 tgbot 按原邮箱匹配在线状态。
		onlineClients = append(onlineClients, origEmail)
		// perInbound 保持未乘倍率的原始增量（与 xray 入站统计口径一致，
		// 仅用于残差日志与入站回退，不参与客户端计费）。
		d := perInbound[target]
		d.up += traffic.Up
		d.down += traffic.Down
		perInbound[target] = d
	}

	// Set onlineUsers
	if p != nil {
		p.SetOnlineClients(onlineClients)
	}

	// apex33: do NOT tx.Save() the whole ClientTraffic rows here.
	// Save() writes every field, including daily_reset_last_date whose
	// old `default:` tag made GORM emit a bare DEFAULT keyword that
	// SQLite rejects ("near DEFAULT: syntax error"), so the whole
	// 10s traffic job silently dropped ALL client counters while
	// inbound counters (saved separately) kept rising. Update only
	// the fields this job owns, so a NULL/empty date field can never
	// break traffic counting again.
	// v56: 一律按 (inbound_id, email) 定位行，不能只按 email，否则会把
	// 同一 email 在其他入站的行也写成同一份值。
	for _, ct := range dbClientTraffics {
		if err := tx.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", ct.InboundId, ct.Email).Updates(map[string]any{
			"up":          ct.Up,
			"down":        ct.Down,
			"all_time":    ct.AllTime,
			"last_online": ct.LastOnline,
			"expiry_time": ct.ExpiryTime,
		}).Error; err != nil {
			logger.Warning("AddClientTraffic update data ", err)
		}
	}

	return perInbound, nil
}

func (s *InboundService) adjustTraffics(tx *gorm.DB, dbClientTraffics []*xray.ClientTraffic) ([]*xray.ClientTraffic, error) {
	inboundIds := make([]int, 0, len(dbClientTraffics))
	for _, dbClientTraffic := range dbClientTraffics {
		if dbClientTraffic.ExpiryTime < 0 {
			inboundIds = append(inboundIds, dbClientTraffic.InboundId)
		}
	}

	if len(inboundIds) > 0 {
		var inbounds []*model.Inbound
		err := tx.Model(model.Inbound{}).Where("id IN (?)", inboundIds).Find(&inbounds).Error
		if err != nil {
			return nil, err
		}
		for inbound_index := range inbounds {
			settings := map[string]any{}
			json.Unmarshal([]byte(inbounds[inbound_index].Settings), &settings)
			clients, ok := settings["clients"].([]any)
			if ok {
				var newClients []any
				for client_index := range clients {
					// 安全断言：settings 是用户可编辑的 JSON，clients 里混入
					// 非对象条目或 expiryTime 写成字符串时，裸断言会 panic
					// 打崩 10 秒流量任务。畸形条目原样保留、不处理。
					c, ok := clients[client_index].(map[string]any)
					if !ok {
						newClients = append(newClients, clients[client_index])
						continue
					}
					for traffic_index := range dbClientTraffics {
						// v56-perinbound: 必须同时匹配入站 id，只按 email 会误改
						// 该客户端在其他入站的行。
						if dbClientTraffics[traffic_index].ExpiryTime < 0 && c["email"] == dbClientTraffics[traffic_index].Email && dbClientTraffics[traffic_index].InboundId == inbounds[inbound_index].Id {
							oldExpiryTime, ok := c["expiryTime"].(float64)
							if !ok {
								break
							}
							newExpiryTime := (time.Now().Unix() * 1000) - int64(oldExpiryTime)
							c["expiryTime"] = newExpiryTime
							c["updated_at"] = time.Now().Unix() * 1000
							dbClientTraffics[traffic_index].ExpiryTime = newExpiryTime
							break
						}
					}
					// Backfill created_at and updated_at
					if _, ok := c["created_at"]; !ok {
						c["created_at"] = time.Now().Unix() * 1000
					}
					c["updated_at"] = time.Now().Unix() * 1000
					newClients = append(newClients, any(c))
				}
				settings["clients"] = newClients
				modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
				if err != nil {
					return nil, err
				}

				inbounds[inbound_index].Settings = string(modifiedSettings)
			}
		}
		err = tx.Save(inbounds).Error
		if err != nil {
			logger.Warning("AddClientTraffic update inbounds ", err)
			logger.Error(inbounds)
		}
	}

	return dbClientTraffics, nil
}

func (s *InboundService) autoRenewClients(tx *gorm.DB) (bool, int64, error) {
	// check for time expired
	var traffics []*xray.ClientTraffic
	now := time.Now().Unix() * 1000
	var err, err1 error

	err = tx.Model(xray.ClientTraffic{}).Where("reset > 0 and expiry_time > 0 and expiry_time <= ?", now).Find(&traffics).Error
	if err != nil {
		return false, 0, err
	}
	// return if there is no client to renew
	if len(traffics) == 0 {
		return false, 0, nil
	}

	var inbound_ids []int
	var inbounds []*model.Inbound
	needRestart := false
	var clientsToAdd []struct {
		protocol  string
		tag       string
		inboundId int
		client    map[string]any
	}

	for _, traffic := range traffics {
		inbound_ids = append(inbound_ids, traffic.InboundId)
	}
	err = tx.Model(model.Inbound{}).Where("id IN ?", inbound_ids).Find(&inbounds).Error
	if err != nil {
		return false, 0, err
	}
	// v56-perinbound: 续期清零的量要从所属入站扣减（与单客户端重置一致），
	// 否则入站会对不上名下客户端之和。
	var cleared []struct {
		inboundId int
		up, down  int64
	}
	for inbound_index := range inbounds {
		settings := map[string]any{}
		json.Unmarshal([]byte(inbounds[inbound_index].Settings), &settings)
		// 安全断言：settings 畸形（无 clients / clients 非数组 / 条目非
		// 对象 / email 非字符串）时跳过该入站，裸断言会 panic 打崩
		// 10 秒流量任务、所有客户端续期与计数一起停。
		clients, ok := settings["clients"].([]any)
		if !ok {
			continue
		}
		for client_index := range clients {
			c, ok := clients[client_index].(map[string]any)
			if !ok {
				continue
			}
			clientEmail, _ := c["email"].(string)
			for traffic_index, traffic := range traffics {
				// v56-perinbound: 必须同时匹配入站 id，只按 email 会误清
				// 该客户端在其他入站的行。
				if clientEmail != "" && traffic.Email == clientEmail && traffic.InboundId == inbounds[inbound_index].Id {
					newExpiryTime := traffic.ExpiryTime
					for newExpiryTime < now {
						newExpiryTime += (int64(traffic.Reset) * 86400000)
					}
					c["expiryTime"] = newExpiryTime
					traffics[traffic_index].ExpiryTime = newExpiryTime
					cleared = append(cleared, struct {
						inboundId int
						up, down  int64
					}{traffic.InboundId, traffic.Up, traffic.Down})
					traffics[traffic_index].Down = 0
					traffics[traffic_index].Up = 0
					if !traffic.Enable && !traffic.ManualDisabled {
						traffics[traffic_index].Enable = true
						c["enable"] = true // apex71: keep settings toggle in sync
						clientsToAdd = append(clientsToAdd,
							struct {
								protocol  string
								tag       string
								inboundId int
								client    map[string]any
							}{
								protocol:  string(inbounds[inbound_index].Protocol),
								tag:       inbounds[inbound_index].Tag,
								inboundId: inbounds[inbound_index].Id,
								client:    c,
							})
					}
					clients[client_index] = any(c)
					break
				}
			}
		}
		settings["clients"] = clients
		newSettings, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return false, 0, err
		}
		inbounds[inbound_index].Settings = string(newSettings)
	}
	// v56-perinbound: 续期清零的客户端流量从所属入站扣减。
	for _, c := range cleared {
		if err := subtractFromInbound(tx, c.inboundId, c.up, c.down); err != nil {
			return false, 0, err
		}
	}
	err = tx.Save(inbounds).Error
	if err != nil {
		return false, 0, err
	}
	err = tx.Save(traffics).Error
	if err != nil {
		return false, 0, err
	}
	if p != nil {
		err1 = s.xrayApi.Init(p.GetAPIPort())
		if err1 != nil {
			return true, int64(len(traffics)), nil
		}
		for _, clientToAdd := range clientsToAdd {
			// 方案3：交给 xray 的邮箱带入站后缀。注意 clientToAdd.client 是
			// settings 里的原 map，须复制后再改 email，绝不能改写库里的值。
			err1 = s.xrayApi.AddUser(clientToAdd.protocol, clientToAdd.tag, withXrayEmail(clientToAdd.client, clientToAdd.inboundId))
			if err1 != nil {
				needRestart = true
			}
		}
		s.xrayApi.Close()
	}
	return needRestart, int64(len(traffics)), nil
}

func (s *InboundService) disableInvalidInbounds(tx *gorm.DB) (bool, int64, error) {
	now := time.Now().Unix() * 1000
	needRestart := false

	if p != nil {
		var tags []string
		err := tx.Table("inbounds").
			Select("inbounds.tag").
			Where("((total > 0 and up + down >= total) or (expiry_time > 0 and expiry_time <= ?)) and enable = ?", now, true).
			Scan(&tags).Error
		if err != nil {
			return false, 0, err
		}
		s.xrayApi.Init(p.GetAPIPort())
		for _, tag := range tags {
			err1 := s.xrayApi.DelInbound(tag)
			if err1 == nil {
				logger.Debug("Inbound disabled by api:", tag)
			} else {
				logger.Debug("Error in disabling inbound by api:", err1)
				needRestart = true
			}
		}
		s.xrayApi.Close()
	}

	result := tx.Model(model.Inbound{}).
		Where("((total > 0 and up + down >= total) or (expiry_time > 0 and expiry_time <= ?)) and enable = ?", now, true).
		Update("enable", false)
	err := result.Error
	count := result.RowsAffected
	return needRestart, count, err
}

// 中文注释: 读所有入站 settings，返回「超量后应断网」的 (入站 id, email) 集合，
// 即 settings JSON 里 quotaThrottle 显式为 false 的客户端。
// quotaThrottle 缺失时默认开（true），不能用 model.Client 的 bool 零值判断
// （缺失会被 unmarshaler 成 false 而误关），所以这里用 map[string]any 按
// key 是否存在来读。解析失败的入站按默认开处理（不进集合）。
func (s *InboundService) quotaThrottleOffClients(tx *gorm.DB) map[string]bool {
	off := map[string]bool{}
	var inbounds []model.Inbound
	if err := tx.Model(&model.Inbound{}).Select("id", "settings").Find(&inbounds).Error; err != nil {
		logger.Warning("Error in loading inbounds for quotaThrottle check:", err)
		return off
	}
	for _, inb := range inbounds {
		var settings map[string]any
		if err := json.Unmarshal([]byte(inb.Settings), &settings); err != nil {
			continue
		}
		clients, ok := settings["clients"].([]any)
		if !ok {
			continue
		}
		for _, c := range clients {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			email, _ := cm["email"].(string)
			if email == "" {
				continue
			}
			// 只有显式 false 才进集合；true 或缺失都默认开。
			if v, ok := cm["quotaThrottle"]; ok {
				if b, ok := v.(bool); ok && !b {
					off[fmt.Sprintf("%d|%s", inb.Id, email)] = true
				}
			}
		}
	}
	return off
}

// apex71: keep the settings-JSON client "enable" flag (what the panel
// toggle renders) in sync with client_traffics.enable when a client is
// auto-disabled (quota exhausted / expired) or re-enabled by a reset.
// Before this, auto-disable only flipped client_traffics.enable, so the
// panel toggle still showed ON for a disabled client.
func syncClientEnableInSettings(tx *gorm.DB, inboundId int, email string, enable bool) error {
	var inbound model.Inbound
	if err := tx.Model(model.Inbound{}).Select("id", "settings").Where("id = ?", inboundId).First(&inbound).Error; err != nil {
		return err
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
		return nil // unparseable settings: leave untouched, traffic row is authoritative
	}
	clients, ok := settings["clients"].([]any)
	if !ok {
		return nil
	}
	changed := false
	for _, c := range clients {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if e, _ := cm["email"].(string); e == email {
			if cur, _ := cm["enable"].(bool); cur != enable {
				cm["enable"] = enable
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	settings["clients"] = clients
	newSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return tx.Model(model.Inbound{}).Where("id = ?", inboundId).Update("settings", string(newSettings)).Error
}

func (s *InboundService) disableInvalidClients(tx *gorm.DB) (bool, int64, error) {
	now := time.Now().Unix() * 1000
	needRestart := false

	// 候选：超量或到期且仍启用的客户端行。带上判定所需的字段，以便区分
	// 「到期」（始终禁用）与「超量」（看 quotaThrottle）。
	type invalidCandidate struct {
		InboundID  int    `gorm:"column:inbound_id"`
		Tag        string `gorm:"column:tag"`
		Email      string `gorm:"column:email"`
		Up         int64  `gorm:"column:up"`
		Down       int64  `gorm:"column:down"`
		Total      int64  `gorm:"column:total"`
		ExpiryTime int64  `gorm:"column:expiry_time"`
	}
	var candidates []invalidCandidate
	err := tx.Table("inbounds").
		Select("inbounds.id as inbound_id, inbounds.tag, client_traffics.email, client_traffics.up, client_traffics.down, client_traffics.total, client_traffics.expiry_time").
		Joins("JOIN client_traffics ON inbounds.id = client_traffics.inbound_id").
		Where("((client_traffics.total > 0 AND client_traffics.up + client_traffics.down >= client_traffics.total) OR (client_traffics.expiry_time > 0 AND client_traffics.expiry_time <= ?)) AND client_traffics.enable = ?", now, true).
		Scan(&candidates).Error
	if err != nil {
		return false, 0, err
	}

	// 超量后应断网的客户端集合（quotaThrottle 显式 false）。
	off := s.quotaThrottleOffClients(tx)

	// 逐行判定：到期始终禁用；超量只有 quotaThrottle 显式 false 才禁用，
	// 否则跳过（留给 client-guard 限速）。与原逻辑相比，唯一的改动就是
	// 后者；禁用行照旧走 xray API 移除 + 库里 enable=false。
	if p != nil {
		s.xrayApi.Init(p.GetAPIPort())
	}
	var count int64
	for _, c := range candidates {
		expired := c.ExpiryTime > 0 && c.ExpiryTime <= now
		overQuota := c.Total > 0 && c.Up+c.Down >= c.Total
		if overQuota && !expired && !off[fmt.Sprintf("%d|%s", c.InboundID, c.Email)] {
			continue
		}
		if p != nil {
			// 方案3：xray 里的用户邮箱带入站后缀，禁用移除须用带后缀的邮箱。
			liveEmail := xray.XrayEmail(c.InboundID, c.Email)
			err1 := s.xrayApi.RemoveUser(c.Tag, liveEmail)
			if err1 == nil {
				logger.Debug("Client disabled by api:", c.Email)
			} else if strings.Contains(err1.Error(), fmt.Sprintf("User %s not found.", liveEmail)) {
				logger.Debug("User is already disabled. Nothing to do more...")
			} else {
				logger.Debug("Error in disabling client by api:", err1)
				needRestart = true
			}
		}
		res := tx.Model(xray.ClientTraffic{}).
			Where("inbound_id = ? AND email = ? AND enable = ?", c.InboundID, c.Email, true).
			Update("enable", false)
		if res.Error != nil {
			if p != nil {
				s.xrayApi.Close()
			}
			return needRestart, count, res.Error
		}
		count += res.RowsAffected
		if res.RowsAffected > 0 {
			if err := syncClientEnableInSettings(tx, c.InboundID, c.Email, false); err != nil {
				logger.Warning("apex71: sync settings enable=false failed:", c.Email, err)
			}
		}
	}
	if p != nil {
		s.xrayApi.Close()
	}
	// apex71 stock reconciliation: rows auto-disabled before this fix
	// have client_traffics.enable=false but settings enable still true,
	// so the panel toggle shows ON. Sync those (over-quota/expired only;
	// manually disabled clients are not touched).
	var stale []invalidCandidate
	if err := tx.Table("inbounds").
		Select("inbounds.id as inbound_id, inbounds.tag, client_traffics.email, client_traffics.up, client_traffics.down, client_traffics.total, client_traffics.expiry_time").
		Joins("JOIN client_traffics ON inbounds.id = client_traffics.inbound_id").
		Where("((client_traffics.total > 0 AND client_traffics.up + client_traffics.down >= client_traffics.total) OR (client_traffics.expiry_time > 0 AND client_traffics.expiry_time <= ?)) AND client_traffics.enable = ?", now, false).
		Scan(&stale).Error; err == nil {
		for _, c := range stale {
			expired := c.ExpiryTime > 0 && c.ExpiryTime <= now
			overQuota := c.Total > 0 && c.Up+c.Down >= c.Total
			if overQuota && !expired && !off[fmt.Sprintf("%d|%s", c.InboundID, c.Email)] {
				continue
			}
			if err := syncClientEnableInSettings(tx, c.InboundID, c.Email, false); err != nil {
				logger.Warning("apex71: stock sync settings enable=false failed:", c.Email, err)
			}
		}
	}
	return needRestart, count, nil
}

func (s *InboundService) GetInboundTags() (string, error) {
	db := database.GetDB()
	var inboundTags []string
	err := db.Model(model.Inbound{}).Select("tag").Find(&inboundTags).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return "", err
	}
	tags, _ := json.Marshal(inboundTags)
	return string(tags), nil
}

// v56-perinbound: 把旧的“一个 email 一行”拆成“一个 (入站, email) 一行”。
// 旧库的唯一索引在 email 单列上，先删掉它，再建 (inbound_id, email) 复合
// 唯一索引（AutoMigrate 也会建，这里用 IF NOT EXISTS 兜底），然后为每个
// 入站设置里的客户端补齐行：已有行保留原流量（历史总量记在它原来的入站名
// 下），缺失的行新建、流量为 0、限额/到期/重置从该入站的客户端设置复制。
// 另：历史数据本身已对不上（旧模型下某客户端的全量记在一行里，入站却只
// 记自己那份，如入站 16 只有 754MB、名下客户端行却有 5.98GB），且真实的
// 历史分入站比例已无从得知，无法追溯拆分。v58 回归修复：曾经的“首次升级
// 把当期计数一次性清零、从 0 建立一致基线”已删除——该清零只由 settings
// 标记键 v56_traffic_split_done 门控，而经 v57 线升级的线上库可能根本没有
// 该标记，apex58 首次启动会把线上 GB 级当期计数误判为“首次升级”并全部
// 清零（zouter 试点事故：重启后计数从 GB 级掉到 KB 级）。当期计数是用户
// live 数据，启动迁移绝不能清零；基线差异由 10 秒同步的增量记账维护，
// 历史总量由 all_time 保留。
// 补行（第 3 步）幂等，每次启动都可安全重跑。
func (s *InboundService) MigrationSplitClientTrafficsByInbound() {
	db := database.GetDB()

	// 1. 删旧的 email 单列唯一索引（若存在），否则同一 email 无法多行。
	type idxRow struct {
		Seq     int
		Name    string
		Unique  int
		Origin  string
		Partial int
	}
	var idxList []idxRow
	if err := db.Raw(`PRAGMA index_list(client_traffics)`).Scan(&idxList).Error; err == nil {
		for _, idx := range idxList {
			if idx.Unique != 1 {
				continue
			}
			type colRow struct {
				Seqno int
				Cid   int
				Name  string
			}
			var cols []colRow
			if err := db.Raw(`PRAGMA index_info(` + idx.Name + `)`).Scan(&cols).Error; err != nil {
				continue
			}
			if len(cols) == 1 && cols[0].Name == "email" {
				if err := db.Exec(`DROP INDEX IF EXISTS ` + idx.Name).Error; err != nil {
					logger.Warning("v56-perinbound: 删除旧 email 唯一索引失败 ", err)
				} else {
					logger.Infof("v56-perinbound: 已删除旧 email 单列唯一索引 %s", idx.Name)
				}
			}
		}
	}
	// 2. 建 (inbound_id, email) 复合唯一索引（AutoMigrate 也会建，兜底）。
	db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_ct_inbound_email ON client_traffics(inbound_id, email)`)
	// 3. 为每个入站设置里的客户端补齐行（INSERT OR IGNORE，幂等）。
	var inbounds []*model.Inbound
	if err := db.Model(model.Inbound{}).Select("id", "settings").Find(&inbounds).Error; err != nil {
		return
	}
	for _, inb := range inbounds {
		clients, err := s.GetClients(inb)
		if err != nil {
			continue
		}
		for _, c := range clients {
			if c.Email == "" {
				continue
			}
			db.Exec(`INSERT OR IGNORE INTO client_traffics
				(inbound_id, email, enable, up, down, all_time, expiry_time, total, reset, daily_reset, daily_reset_last_date, last_online)
				VALUES (?, ?, 1, 0, 0, 0, ?, ?, ?, 0, '', 0)`,
				inb.Id, c.Email, c.ExpiryTime, c.TotalGB, c.Reset)
		}
	}
	// 4. v58 回归修复：曾经的“首次升级当期计数清零一次”已删除。
	// 该清零只由 settings 标记键 v56_traffic_split_done 门控；线上库
	// （如经 v57 线升级的库）可能根本没有该标记，于是 apex58 首次启动
	// 把线上 GB 级当期计数误判为“首次升级”并全部清零（zouter 试点事故）。
	// 当期计数是用户 live 数据，启动迁移绝不能清零；仅补记标记（幂等），
	// 不再动任何计数。基线差异由 10 秒同步的增量记账维护，历史由 all_time 保留。
	var marker int64
	db.Raw(`SELECT COUNT(*) FROM settings WHERE key = 'v56_traffic_split_done'`).Scan(&marker)
	if marker == 0 {
		db.Exec(`INSERT INTO settings (key, value) VALUES ('v56_traffic_split_done', '1')`)
		logger.Infof("v58-traffic: v56 split marker recorded; live counters preserved (destructive baseline reset removed)")
	}
}

// v56-perinbound: 按 (入站, 客户端) 删孤儿行。某入站设置里已没有该
// 客户端时，只删该入站的那一行；该客户端在其他入站的行保留。
func (s *InboundService) MigrationRemoveOrphanedTraffics() {
	db := database.GetDB()
	db.Exec(`
		DELETE FROM client_traffics
		WHERE NOT EXISTS (
			SELECT 1
			FROM inbounds,
				JSON_EACH(JSON_EXTRACT(inbounds.settings, '$.clients')) AS client
			WHERE inbounds.id = client_traffics.inbound_id
				AND JSON_EXTRACT(client.value, '$.email') = client_traffics.email
		)
	`)
}

func (s *InboundService) AddClientStat(tx *gorm.DB, inboundId int, client *model.Client) error {
	clientTraffic := xray.ClientTraffic{}
	clientTraffic.InboundId = inboundId
	clientTraffic.Email = client.Email
	clientTraffic.Total = client.TotalGB
	clientTraffic.ExpiryTime = client.ExpiryTime
	clientTraffic.Enable = client.Enable
	clientTraffic.ManualDisabled = !client.Enable
	clientTraffic.Up = 0
	clientTraffic.Down = 0
	clientTraffic.Reset = client.Reset
	// v56-perinbound: 行可能已由启动迁移预建（入站设置里已有该客户端），
	// 用 upsert 保证幂等；已存在时只刷新限额/到期/重置，不清零流量。
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "inbound_id"}, {Name: "email"}},
		DoUpdates: clause.AssignmentColumns([]string{"total", "expiry_time", "reset", "enable", "manual_disabled"}),
	}).Create(&clientTraffic).Error
}

// v56-perinbound: 只更新指定入站的那一行，不动该 email 在其他入站的行。
func (s *InboundService) UpdateClientStat(tx *gorm.DB, inboundId int, email string, client *model.Client) error {
	result := tx.Model(xray.ClientTraffic{}).
		Where("inbound_id = ? AND email = ?", inboundId, email).
		Updates(map[string]any{
			"enable":          client.Enable,
			"manual_disabled": !client.Enable,
			"email":           client.Email,
			"total":       client.TotalGB,
			"expiry_time": client.ExpiryTime,
			"reset":       client.Reset,
		})
	err := result.Error
	return err
}

// M1: 客户端改名时只改本入站的后缀键行（oldEmail#id → newEmail#id）。
// 另兼容旧数据：行键为原始 email 的遗留行也一并改名（旧版单行共享，
// 改名即针对该 email 本身）。
func (s *InboundService) UpdateClientIPs(tx *gorm.DB, inboundId int, oldEmail string, newEmail string) error {
	if err := tx.Model(model.InboundClientIps{}).Where("client_email = ?", clientIPsKey(oldEmail, inboundId)).Update("client_email", clientIPsKey(newEmail, inboundId)).Error; err != nil {
		return err
	}
	return tx.Model(model.InboundClientIps{}).Where("client_email = ?", oldEmail).Update("client_email", newEmail).Error
}

func (s *InboundService) DelClientStat(tx *gorm.DB, inboundId int, email string) error {
	// v36-clientsync: deleting a client also removes its amounts from
	// its inbound, in the same tx, so the inbound total stays equal
	// to the sum of its remaining clients.
	// v56-perinbound: 只删指定入站的那一行，该 email 在其他入站的行保留。
	var traffic xray.ClientTraffic
	if err := tx.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", inboundId, email).First(&traffic).Error; err == nil {
		if err := subtractFromInbound(tx, traffic.InboundId, traffic.Up, traffic.Down); err != nil {
			return err
		}
	}
	return tx.Where("inbound_id = ? AND email = ?", inboundId, email).Delete(xray.ClientTraffic{}).Error
}

// M1: 只删 (email, inboundId) 对应的那一行（后缀键 email#inboundId），
// 不动该 email 在其他入站的行；旧版按 email 全删。
func (s *InboundService) DelClientIPs(tx *gorm.DB, inboundId int, email string) error {
	return tx.Where("client_email = ?", clientIPsKey(email, inboundId)).Delete(model.InboundClientIps{}).Error
}

// clientIPsKey 是 inbound_client_ips 的行键约定：email#inboundId，与
// xray 邮箱后缀格式一致（见 xray.XrayEmail），每个 (email, inbound)
// 唯一。表结构不改（ClientEmail 仍是 unique 列）；H4 的
// check_client_ip_job 也按此约定读写同一张表（access log 里的邮箱
// 本就带后缀，行键原样用它）。
func clientIPsKey(email string, inboundId int) string {
	return xray.XrayEmail(inboundId, email)
}

// escapeLike 转义 LIKE 通配符（% _ \），供后缀键前缀匹配用。
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (s *InboundService) GetClientInboundByTrafficID(trafficId int) (traffic *xray.ClientTraffic, inbound *model.Inbound, err error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	err = db.Model(xray.ClientTraffic{}).Where("id = ?", trafficId).Find(&traffics).Error
	if err != nil {
		logger.Warningf("Error retrieving ClientTraffic with trafficId %d: %v", trafficId, err)
		return nil, nil, err
	}
	if len(traffics) > 0 {
		inbound, err = s.GetInbound(traffics[0].InboundId)
		return traffics[0], inbound, err
	}
	return nil, nil, nil
}

func (s *InboundService) GetClientInboundByEmail(email string) (traffic *xray.ClientTraffic, inbound *model.Inbound, err error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	// v56-perinbound: 多入站时取最近活跃的那一行（该客户端最近走的入站），
	// 单入站时与原来一致。
	err = db.Model(xray.ClientTraffic{}).Where("email = ?", email).Order("last_online DESC").Find(&traffics).Error
	if err != nil {
		logger.Warningf("Error retrieving ClientTraffic with email %s: %v", email, err)
		return nil, nil, err
	}
	if len(traffics) > 0 {
		inbound, err = s.GetInbound(traffics[0].InboundId)
		return traffics[0], inbound, err
	}
	return nil, nil, nil
}

// v60-scoped: 同名多入站时按 (email, inbound_id) 精确取一行。只按 email
// 取最近上线那一行会在操作非最近入站时取错行——toggle 每日/每月重置曾
// 因此报 client not found in inbound（GIA 优化线路5 在入站 11 与 17
// 都有，点非最近上线那个入站的开关就报错）。
func (s *InboundService) GetClientInboundByEmailAndInbound(email string, inboundId int) (traffic *xray.ClientTraffic, inbound *model.Inbound, err error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	err = db.Model(xray.ClientTraffic{}).Where("email = ? AND inbound_id = ?", email, inboundId).Find(&traffics).Error
	if err != nil {
		logger.Warningf("Error retrieving ClientTraffic with email %s inbound %d: %v", email, inboundId, err)
		return nil, nil, err
	}
	if len(traffics) > 0 {
		inbound, err = s.GetInbound(traffics[0].InboundId)
		return traffics[0], inbound, err
	}
	return nil, nil, nil
}

func (s *InboundService) GetClientByEmail(clientEmail string) (*xray.ClientTraffic, *model.Client, error) {
	traffic, inbound, err := s.GetClientInboundByEmail(clientEmail)
	if err != nil {
		return nil, nil, err
	}
	if inbound == nil {
		return nil, nil, common.NewError("Inbound Not Found For Email:", clientEmail)
	}

	clients, err := s.GetClients(inbound)
	if err != nil {
		return nil, nil, err
	}

	for _, client := range clients {
		if client.Email == clientEmail {
			return traffic, &client, nil
		}
	}

	return nil, nil, common.NewError("Client Not Found In Inbound For Email:", clientEmail)
}

// v60-scoped: GetClientByEmail 的 (email, inbound_id) 精确版。设备限制
// 封禁/解封（check_client_ip_job）手头有 info.InboundId，却用只按 email
// 取最近上线行那个版本：同名多入站且各入站 UUID 不同时，封禁后恢复的
// 会是另一个入站的 UUID，等于恢复错用户。
func (s *InboundService) GetClientByEmailAndInbound(clientEmail string, inboundId int) (*xray.ClientTraffic, *model.Client, error) {
	traffic, inbound, err := s.GetClientInboundByEmailAndInbound(clientEmail, inboundId)
	if err != nil {
		return nil, nil, err
	}
	if inbound == nil {
		return nil, nil, common.NewError("Inbound Not Found For Email:", clientEmail)
	}

	clients, err := s.GetClients(inbound)
	if err != nil {
		return nil, nil, err
	}

	for _, client := range clients {
		if client.Email == clientEmail {
			return traffic, &client, nil
		}
	}

	return nil, nil, common.NewError("Client Not Found In Inbound For Email:", clientEmail)
}

func (s *InboundService) SetClientTelegramUserID(trafficId int, tgId int64) (bool, error) {
	traffic, inbound, err := s.GetClientInboundByTrafficID(trafficId)
	if err != nil {
		return false, err
	}
	if inbound == nil {
		return false, common.NewError("Inbound Not Found For Traffic ID:", trafficId)
	}

	clientEmail := traffic.Email

	oldClients, err := s.GetClients(inbound)
	if err != nil {
		return false, err
	}

	clientId := ""

	for _, oldClient := range oldClients {
		if oldClient.Email == clientEmail {
			switch inbound.Protocol {
			case "trojan":
				clientId = oldClient.Password
			case "hysteria":
				clientId = oldClient.Auth
			case "shadowsocks":
				clientId = oldClient.Email
			default:
				clientId = oldClient.ID
			}
			break
		}
	}

	if len(clientId) == 0 {
		return false, common.NewError("Client Not Found For Email:", clientEmail)
	}

	var settings map[string]any
	err = json.Unmarshal([]byte(inbound.Settings), &settings)
	if err != nil {
		return false, err
	}
	clients := settings["clients"].([]any)
	var newClients []any
	for client_index := range clients {
		c := clients[client_index].(map[string]any)
		if c["email"] == clientEmail {
			c["tgId"] = tgId
			c["updated_at"] = time.Now().Unix() * 1000
			newClients = append(newClients, any(c))
		}
	}
	settings["clients"] = newClients
	modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return false, err
	}
	inbound.Settings = string(modifiedSettings)
	needRestart, err := s.UpdateInboundClient(inbound, clientId)
	return needRestart, err
}

func (s *InboundService) checkIsEnabledByEmail(clientEmail string) (bool, error) {
	_, inbound, err := s.GetClientInboundByEmail(clientEmail)
	if err != nil {
		return false, err
	}
	if inbound == nil {
		return false, common.NewError("Inbound Not Found For Email:", clientEmail)
	}

	clients, err := s.GetClients(inbound)
	if err != nil {
		return false, err
	}

	isEnable := false

	for _, client := range clients {
		if client.Email == clientEmail {
			isEnable = client.Enable
			break
		}
	}

	return isEnable, err
}

func (s *InboundService) ToggleClientEnableByEmail(clientEmail string) (bool, bool, error) {
	_, inbound, err := s.GetClientInboundByEmail(clientEmail)
	if err != nil {
		return false, false, err
	}
	if inbound == nil {
		return false, false, common.NewError("Inbound Not Found For Email:", clientEmail)
	}

	oldClients, err := s.GetClients(inbound)
	if err != nil {
		return false, false, err
	}

	clientId := ""
	clientOldEnabled := false

	for _, oldClient := range oldClients {
		if oldClient.Email == clientEmail {
			switch inbound.Protocol {
			case "trojan":
				clientId = oldClient.Password
			case "hysteria":
				clientId = oldClient.Auth
			case "shadowsocks":
				clientId = oldClient.Email
			default:
				clientId = oldClient.ID
			}
			clientOldEnabled = oldClient.Enable
			break
		}
	}

	if len(clientId) == 0 {
		return false, false, common.NewError("Client Not Found For Email:", clientEmail)
	}

	var settings map[string]any
	err = json.Unmarshal([]byte(inbound.Settings), &settings)
	if err != nil {
		return false, false, err
	}
	clients := settings["clients"].([]any)
	var newClients []any
	for client_index := range clients {
		c := clients[client_index].(map[string]any)
		if c["email"] == clientEmail {
			c["enable"] = !clientOldEnabled
			c["updated_at"] = time.Now().Unix() * 1000
			newClients = append(newClients, any(c))
		}
	}
	settings["clients"] = newClients
	modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return false, false, err
	}
	inbound.Settings = string(modifiedSettings)

	needRestart, err := s.UpdateInboundClient(inbound, clientId)
	if err != nil {
		return false, needRestart, err
	}

	return !clientOldEnabled, needRestart, nil
}

func (s *InboundService) ResetClientIpLimitByEmail(clientEmail string, count int) (bool, error) {
	_, inbound, err := s.GetClientInboundByEmail(clientEmail)
	if err != nil {
		return false, err
	}
	if inbound == nil {
		return false, common.NewError("Inbound Not Found For Email:", clientEmail)
	}

	oldClients, err := s.GetClients(inbound)
	if err != nil {
		return false, err
	}

	clientId := ""

	for _, oldClient := range oldClients {
		if oldClient.Email == clientEmail {
			switch inbound.Protocol {
			case "trojan":
				clientId = oldClient.Password
			case "hysteria":
				clientId = oldClient.Auth
			case "shadowsocks":
				clientId = oldClient.Email
			default:
				clientId = oldClient.ID
			}
			break
		}
	}

	if len(clientId) == 0 {
		return false, common.NewError("Client Not Found For Email:", clientEmail)
	}

	var settings map[string]any
	err = json.Unmarshal([]byte(inbound.Settings), &settings)
	if err != nil {
		return false, err
	}
	clients := settings["clients"].([]any)
	var newClients []any
	for client_index := range clients {
		c := clients[client_index].(map[string]any)
		if c["email"] == clientEmail {
			c["limitIp"] = count
			c["updated_at"] = time.Now().Unix() * 1000
			newClients = append(newClients, any(c))
		}
	}
	settings["clients"] = newClients
	modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return false, err
	}
	inbound.Settings = string(modifiedSettings)
	needRestart, err := s.UpdateInboundClient(inbound, clientId)
	return needRestart, err
}

func (s *InboundService) ResetClientExpiryTimeByEmail(clientEmail string, expiry_time int64) (bool, error) {
	_, inbound, err := s.GetClientInboundByEmail(clientEmail)
	if err != nil {
		return false, err
	}
	if inbound == nil {
		return false, common.NewError("Inbound Not Found For Email:", clientEmail)
	}

	oldClients, err := s.GetClients(inbound)
	if err != nil {
		return false, err
	}

	clientId := ""

	for _, oldClient := range oldClients {
		if oldClient.Email == clientEmail {
			switch inbound.Protocol {
			case "trojan":
				clientId = oldClient.Password
			case "hysteria":
				clientId = oldClient.Auth
			case "shadowsocks":
				clientId = oldClient.Email
			default:
				clientId = oldClient.ID
			}
			break
		}
	}

	if len(clientId) == 0 {
		return false, common.NewError("Client Not Found For Email:", clientEmail)
	}

	var settings map[string]any
	err = json.Unmarshal([]byte(inbound.Settings), &settings)
	if err != nil {
		return false, err
	}
	clients := settings["clients"].([]any)
	var newClients []any
	for client_index := range clients {
		c := clients[client_index].(map[string]any)
		if c["email"] == clientEmail {
			c["expiryTime"] = expiry_time
			c["updated_at"] = time.Now().Unix() * 1000
			newClients = append(newClients, any(c))
		}
	}
	settings["clients"] = newClients
	modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return false, err
	}
	inbound.Settings = string(modifiedSettings)
	needRestart, err := s.UpdateInboundClient(inbound, clientId)
	return needRestart, err
}

func (s *InboundService) ResetClientTrafficLimitByEmail(clientEmail string, totalGB int) (bool, error) {
	if totalGB < 0 {
		return false, common.NewError("totalGB must be >= 0")
	}
	_, inbound, err := s.GetClientInboundByEmail(clientEmail)
	if err != nil {
		return false, err
	}
	if inbound == nil {
		return false, common.NewError("Inbound Not Found For Email:", clientEmail)
	}

	oldClients, err := s.GetClients(inbound)
	if err != nil {
		return false, err
	}

	clientId := ""

	for _, oldClient := range oldClients {
		if oldClient.Email == clientEmail {
			switch inbound.Protocol {
			case "trojan":
				clientId = oldClient.Password
			case "hysteria":
				clientId = oldClient.Auth
			case "shadowsocks":
				clientId = oldClient.Email
			default:
				clientId = oldClient.ID
			}
			break
		}
	}

	if len(clientId) == 0 {
		return false, common.NewError("Client Not Found For Email:", clientEmail)
	}

	var settings map[string]any
	err = json.Unmarshal([]byte(inbound.Settings), &settings)
	if err != nil {
		return false, err
	}
	clients := settings["clients"].([]any)
	var newClients []any
	for client_index := range clients {
		c := clients[client_index].(map[string]any)
		if c["email"] == clientEmail {
			c["totalGB"] = totalGB * 1024 * 1024 * 1024
			c["updated_at"] = time.Now().Unix() * 1000
			newClients = append(newClients, any(c))
		}
	}
	settings["clients"] = newClients
	modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return false, err
	}
	inbound.Settings = string(modifiedSettings)
	needRestart, err := s.UpdateInboundClient(inbound, clientId)
	return needRestart, err
}

// v36-clientsync: subtract a cleared client's up/down from its inbound's
// up/down (clamped at 0, all_time untouched), so the inbound total stays
// equal to the sum of its clients after any client reset or deletion.
// Callers must pass the client's pre-reset amounts; a second call with
// 0 amounts is a no-op, so a retry after a partial reset cannot
// double-subtract. Use the same tx as the client change when one is
// already open, so the two writes commit or roll back together.
func subtractFromInbound(tx *gorm.DB, inboundId int, up, down int64) error {
	if tx == nil || inboundId <= 0 || (up <= 0 && down <= 0) {
		return nil
	}
	return tx.Model(&model.Inbound{}).Where("id = ?", inboundId).Updates(map[string]any{
		"up":   gorm.Expr("CASE WHEN up >= ? THEN up - ? ELSE 0 END", up, up),
		"down": gorm.Expr("CASE WHEN down >= ? THEN down - ? ELSE 0 END", down, down),
	}).Error
}

// v56-perinbound: 按 email 重置即重置该客户端在所有入站的行，
// 每行清零并从各自入站扣减，保持 入站 == 名下客户端之和。
func (s *InboundService) ResetClientTrafficByEmail(clientEmail string) error {
	db := database.GetDB()

	var rows []xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", clientEmail).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	tx := db.Begin()
	for _, traffic := range rows {
		if err := tx.Model(xray.ClientTraffic{}).
			Where("inbound_id = ? AND email = ?", traffic.InboundId, clientEmail).
			Updates(map[string]any{"enable": true, "up": 0, "down": 0}).Error; err != nil {
			tx.Rollback()
			return err
		}
		if err := subtractFromInbound(tx, traffic.InboundId, traffic.Up, traffic.Down); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit().Error
}

func (s *InboundService) ResetClientTraffic(id int, clientEmail string) (bool, error) {
	needRestart := false

	// v56-perinbound: 只重置该入站下的这一行（该 email 在其他入站的行不动）。
	traffic, err := s.GetClientTrafficByInboundEmail(id, clientEmail)
	if err != nil {
		return false, err
	}
	if traffic == nil {
		return false, nil
	}

	if !traffic.Enable {
		inbound, err := s.GetInbound(id)
		if err != nil {
			return false, err
		}
		clients, err := s.GetClients(inbound)
		if err != nil {
			return false, err
		}
		for _, client := range clients {
			if client.Email == clientEmail { // apex71: settings enable may be false from auto-disable; reset must re-add
				s.xrayApi.Init(p.GetAPIPort())
				cipher := ""
				if string(inbound.Protocol) == "shadowsocks" {
					var oldSettings map[string]any
					err = json.Unmarshal([]byte(inbound.Settings), &oldSettings)
					if err != nil {
						return false, err
					}
					cipher = oldSettings["method"].(string)
				}
				// 方案3：交给 xray 的邮箱带入站后缀（见 xray.XrayEmail）。
				err1 := s.xrayApi.AddUser(string(inbound.Protocol), inbound.Tag, map[string]any{
					"email":    xray.XrayEmail(inbound.Id, client.Email),
					"id":       client.ID,
					"security": client.Security,
					"flow":     client.Flow,
					"password": client.Password,
					"cipher":   cipher,
				})
				if err1 == nil {
					logger.Debug("Client enabled due to reset traffic:", clientEmail)
				} else {
					logger.Debug("Error in enabling client by api:", err1)
					needRestart = true
				}
				s.xrayApi.Close()
				break
			}
		}
	}

	// v36-clientsync: capture pre-reset amounts before zeroing, then
	// subtract them from the inbound in the same step, so a manual
	// client reset moves the inbound total by exactly the same amount.
	// v58 (bug 5): the zeroing and the inbound subtract run in ONE
	// transaction (was: bare db.Save then a separate subtract, so a
	// crash/failure between them left inbound != clients sum).
	clearedUp, clearedDown, clearedInboundId := traffic.Up, traffic.Down, traffic.InboundId
	traffic.Up = 0
	traffic.Down = 0
	traffic.Enable = true
	traffic.ManualDisabled = false

	db := database.GetDB()
	tx := db.Begin()
	if err := syncClientEnableInSettings(tx, id, clientEmail, true); err != nil {
		logger.Warning("apex71: sync settings enable=true on reset failed:", clientEmail, err)
	}
	if err := tx.Save(traffic).Error; err != nil {
		tx.Rollback()
		return false, err
	}
	if err := subtractFromInbound(tx, clearedInboundId, clearedUp, clearedDown); err != nil {
		tx.Rollback()
		logger.Warning("v36-clientsync: subtract from inbound failed:", err)
		return false, err
	}
	if err := tx.Commit().Error; err != nil {
		return false, err
	}

	return needRestart, nil
}

func (s *InboundService) ResetAllClientTraffics(id int) error {
	db := database.GetDB()

	whereText := "inbound_id "
	if id == -1 {
		whereText += " > ?"
	} else {
		whereText += " = ?"
	}

	// v36-clientsync: sum the amounts about to be cleared, grouped by
	// inbound, so each inbound can be reduced by exactly that sum.
	type inboundSum struct {
		InboundId int
		Up        int64
		Down      int64
	}
	var sums []inboundSum
	if err := db.Model(xray.ClientTraffic{}).Select("inbound_id, SUM(up) as up, SUM(down) as down").
		Where(whereText, id).Group("inbound_id").Find(&sums).Error; err != nil {
		return err
	}
	tx := db.Begin()
	if err := tx.Model(xray.ClientTraffic{}).
		Where(whereText, id).
		Updates(map[string]any{"up": 0, "down": 0}).Error; err != nil {
		tx.Rollback()
		return err
	}
	// apex86: a bulk reset must not resurrect manually disabled clients.
	if err := tx.Model(xray.ClientTraffic{}).
		Where(whereText, id).
		Where("IFNULL(manual_disabled, 0) = 0").
		Update("enable", true).Error; err != nil {
		tx.Rollback()
		return err
	}
	for _, sum := range sums {
		if err := subtractFromInbound(tx, sum.InboundId, sum.Up, sum.Down); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit().Error
}

// v12: ResetAllClientTrafficsSkipExpired is the guarded variant used ONLY
// by the one-click combined reset and the daily auto-reset. It is identical
// to ResetAllClientTraffics(-1) except it never RE-ENABLES clients that
// are already expired (expiry_time > 0 and <= now): a reset cannot
// resurrect an expired client or fight disableInvalidClients.
// v58 (bug 3): the old version also left expired rows' up/down untouched,
// while ResetAllTraffics() had already zeroed the inbounds — so after a
// global reset inbound (0) != clients sum (expired residuals) forever.
// Now expired rows ARE zeroed like all others; only the enable=true
// re-enable still skips them. Clients set to 到期顺延 are not affected
// by this guard in practice: autoRenewClients extends their expiry before
// they would be skipped, and only an explicitly-renewed client is ever
// re-enabled, at its own expiry, by that separate mechanism.
func (s *InboundService) ResetAllClientTrafficsSkipExpired() error {
	db := database.GetDB()
	now := time.Now().Unix() * 1000

	// v36-clientsync: same subtract as ResetAllClientTraffics, summed over
	// ALL rows (expired included, v58 bug 3). When this runs right after
	// ResetAllTraffics (global/one-click reset) the inbounds are already
	// 0 and the clamp in subtractFromInbound keeps them at 0, so no
	// double effect.
	type inboundSum struct {
		InboundId int
		Up        int64
		Down      int64
	}
	var sums []inboundSum
	if err := db.Model(xray.ClientTraffic{}).Select("inbound_id, SUM(up) as up, SUM(down) as down").
		Where("inbound_id > ?", 0).
		Group("inbound_id").Find(&sums).Error; err != nil {
		return err
	}
	tx := db.Begin()
	// v58 (bug 3): zero up/down on EVERY row, expired included.
	if err := tx.Model(xray.ClientTraffic{}).
		Where("inbound_id > ?", 0).
		Updates(map[string]any{"up": 0, "down": 0}).Error; err != nil {
		tx.Rollback()
		return err
	}
	// Re-enable only non-expired rows; expired rows stay disabled.
	if err := tx.Model(xray.ClientTraffic{}).
		Where("inbound_id > ?", 0).
		Where("expiry_time = 0 OR expiry_time > ?", now).
		Where("IFNULL(manual_disabled, 0) = 0").
		Update("enable", true).Error; err != nil {
		tx.Rollback()
		return err
	}
	for _, sum := range sums {
		if err := subtractFromInbound(tx, sum.InboundId, sum.Up, sum.Down); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit().Error
}

func (s *InboundService) ResetAllTraffics() error {
	db := database.GetDB()

	result := db.Model(model.Inbound{}).
		Where("user_id > ?", 0).
		Updates(map[string]any{"up": 0, "down": 0})

	err := result.Error
	return err
}

func (s *InboundService) SetInboundDailyResetDate(id int, date string) error {
	db := database.GetDB()
	return db.Model(model.Inbound{}).Where("id = ?", id).Update("daily_reset_last_date", date).Error
}

func (s *InboundService) MarkAllInboundsDailyResetDate(date string) error {
	db := database.GetDB()
	return db.Model(model.Inbound{}).Where("id > ?", 0).Update("daily_reset_last_date", date).Error
}

// apex63: 客户端拖动排序——只重排入站 settings JSON 里 clients 数组的
// 顺序并写回数据库。顺序纯展示用：不动 UUID/密码/流量统计、不动
// client_traffics、不碰 xray（客户端集合不变，无需重启或调 API）。
// order 是按新顺序排的 email 列表；email 在同一入站内唯一（M3 查重）。
// 校验按多重集比对：数量必须一致、每个 email 必须恰好消耗一个已存
// 客户端（同名遗留重复按出现顺序配对），否则拒绝、不写库。
func (s *InboundService) ReorderInboundClients(inboundId int, order []string) error {
	inbound, err := s.GetInbound(inboundId)
	if err != nil {
		return err
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
		return err
	}
	rawClients, ok := settings["clients"].([]any)
	if !ok || rawClients == nil {
		return common.NewError("inbound has no clients:", inboundId)
	}
	if len(order) != len(rawClients) {
		return common.NewError("client order length mismatch:", len(order), "expected:", len(rawClients))
	}
	queues := make(map[string][]map[string]any, len(rawClients))
	for _, rc := range rawClients {
		m, ok := rc.(map[string]any)
		if !ok {
			return common.NewError("invalid client entry in inbound settings:", inboundId)
		}
		email, _ := m["email"].(string)
		queues[email] = append(queues[email], m)
	}
	newClients := make([]any, 0, len(rawClients))
	for _, email := range order {
		q := queues[email]
		if len(q) == 0 {
			return common.NewError("unknown client email in reorder:", email)
		}
		newClients = append(newClients, q[0])
		queues[email] = q[1:]
	}
	settings["clients"] = newClients
	newSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	db := database.GetDB()
	result := db.Model(model.Inbound{}).Where("id = ?", inboundId).Update("settings", string(newSettings))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return common.NewError("inbound not found:", inboundId)
	}
	return nil
}

// v12-clientdaily: per-client daily auto-reset toggle. The flag lives on
// the client_traffics row, default OFF, so existing clients are unaffected
// on upgrade and edits never wipe it (see ClientTraffic comment).
// v58 (bug 2): scoped to (inbound_id, email). The old email-only update
// flipped the flag on EVERY inbound row of a shared email; the controller
// already knows the inbound id and passes it down.
func (s *InboundService) ToggleClientDailyReset(inboundId int, email string, enable bool) error {
	db := database.GetDB()
	result := db.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", inboundId, email).Update("daily_reset", enable)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return common.NewError("Client traffic not found:", email)
	}
	// apex70: enabling a client's daily reset must also enable the global
	// task switch, otherwise the job is gated off and silently never runs.
	if enable {
		var settingService SettingService
		if err := settingService.SetDailyResetTrafficEnabled(true); err != nil {
			return err
		}
	}
	return nil
}

func (s *InboundService) SetClientDailyResetDate(inboundId int, email string, date string) error {
	db := database.GetDB()
	return db.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", inboundId, email).Update("daily_reset_last_date", date).Error
}

// v57-monthly: per-client monthly auto-reset toggle, same shape as the
// daily one and likewise scoped to (inbound_id, email). No global
// "reset all" exists for monthly: the job only ever touches rows with
// monthly_reset=1.
func (s *InboundService) ToggleClientMonthlyReset(inboundId int, email string, enable bool) error {
	db := database.GetDB()
	result := db.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", inboundId, email).Update("monthly_reset", enable)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return common.NewError("Client traffic not found:", email)
	}
	// apex70: same as daily — enabling monthly reset enables the global switch.
	if enable {
		var settingService SettingService
		if err := settingService.SetMonthlyResetTrafficEnabled(true); err != nil {
			return err
		}
	}
	return nil
}

func (s *InboundService) SetClientMonthlyResetDate(inboundId int, email string, month string) error {
	db := database.GetDB()
	return db.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", inboundId, email).Update("monthly_reset_last_date", month).Error
}

func (s *InboundService) GetMonthlyResetClientTraffics() ([]*xray.ClientTraffic, error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	err := db.Model(xray.ClientTraffic{}).Where("monthly_reset = ?", true).Find(&traffics).Error
	return traffics, err
}

func (s *InboundService) GetDailyResetClientTraffics() ([]*xray.ClientTraffic, error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	err := db.Model(xray.ClientTraffic{}).Where("daily_reset = ?", true).Find(&traffics).Error
	return traffics, err
}

// v58: reset ONE (inbound, email) row inside an open tx: zero up/down,
// re-enable, subtract the cleared amounts from its inbound. Expired rows
// are skipped entirely. Returns false when the row was skipped.
func resetSingleClientRow(tx *gorm.DB, traffic xray.ClientTraffic, now int64) (bool, error) {
	if traffic.ExpiryTime > 0 && traffic.ExpiryTime <= now {
		return false, nil
	}
	updates := map[string]any{"up": 0, "down": 0}
	if !traffic.ManualDisabled {
		updates["enable"] = true
	}
	if err := tx.Model(xray.ClientTraffic{}).
		Where("inbound_id = ? AND email = ?", traffic.InboundId, traffic.Email).
		Where("expiry_time = 0 OR expiry_time > ?", now).
		Updates(updates).Error; err != nil {
		return false, err
	}
	if err := subtractFromInbound(tx, traffic.InboundId, traffic.Up, traffic.Down); err != nil {
		return false, err
	}
	// apex71: reset re-enables the traffic row; sync the settings toggle.
	// apex86: manually disabled clients stay disabled (toggle untouched).
	if !traffic.ManualDisabled {
		if err := syncClientEnableInSettings(tx, traffic.InboundId, traffic.Email, true); err != nil {
			logger.Warning("apex71: sync settings enable=true on reset failed:", traffic.Email, err)
		}
	}
	return true, nil
}

// v12-clientdaily: reset ONE client only (up/down zeroed, re-enabled like
// the other resets). The WHERE guard means an already-expired client is
// never touched even if called directly: expiry_time must be 0 or in the
// future. No limit/expiry change, no deletions.
func (s *InboundService) ResetSingleClientTraffic(email string) error {
	db := database.GetDB()
	now := time.Now().Unix() * 1000
	// v36-clientsync: daily per-client reset now also subtracts the
	// cleared amounts from the inbound, in the same transaction, so
	// the v17 all-or-nothing inbound zeroing in the daily job is no
	// longer needed (and would double-clear). Expired clients are
	// still skipped entirely, as before.
	// v56-perinbound: 该 email 在多个入站时，逐行重置（已到期行跳过），
	// 每行从各自入站扣减。
	var rows []xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", email).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	tx := db.Begin()
	for _, traffic := range rows {
		if _, err := resetSingleClientRow(tx, traffic, now); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit().Error
}

// v58: reset exactly ONE (inbound, email) row. The daily/monthly jobs use
// this (not ResetSingleClientTraffic) so a flag set on one inbound never
// clears the same email's rows on other inbounds.
func (s *InboundService) ResetSingleClientTrafficByInbound(inboundId int, email string) error {
	db := database.GetDB()
	now := time.Now().Unix() * 1000
	var traffic xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", inboundId, email).First(&traffic).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil
		}
		return err
	}
	tx := db.Begin()
	if _, err := resetSingleClientRow(tx, traffic, now); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit().Error
}

// v39: reset ONE inbound, manually clicked in the inbound menu: its own
// up/down AND ALL client_traffics rows under it (up/down zeroed,
// enable restored), in one transaction, so inbound == sum(clients) == 0
// afterwards. This is deliberately NOT the v12 expired-client guard:
// a manual click is explicit, and it matches the manual per-inbound
// client reset (ResetAllClientTraffics), which also re-enables all
// clients. The guard stays only where it belongs: the daily auto-reset
// and the one-click global reset (ResetAllClientTrafficsSkipExpired).
// No limit/expiry change, no deletions, all_time untouched.
func (s *InboundService) ResetSingleInboundTraffic(id int) error {
	db := database.GetDB()
	tx := db.Begin()
	if err := tx.Model(model.Inbound{}).Where("id = ?", id).Updates(map[string]any{"up": 0, "down": 0}).Error; err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Model(xray.ClientTraffic{}).
		Where("inbound_id = ?", id).
		Updates(map[string]any{"enable": true, "up": 0, "down": 0}).Error; err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit().Error
}

// v17-inboundreset: ResetInboundTrafficOnly zeroes ONLY the inbound's own
// up/down row. It deliberately does NOT touch any client_traffics row
// (no up/down zero, no enable change), does NOT touch allTime, total,
// expiry or limits. It exists so the per-client daily job can align an
// inbound total with its already-reset clients without double-clearing
// them (ResetSingleInboundTraffic would clear clients again).
func (s *InboundService) ResetInboundTrafficOnly(id int) error {
	db := database.GetDB()
	return db.Model(model.Inbound{}).Where("id = ?", id).Updates(map[string]any{"up": 0, "down": 0}).Error
}

// v17-inboundreset: all client_traffics rows of one inbound, for the
// daily-reset alignment check in the job layer.
func (s *InboundService) GetClientTrafficsByInbound(id int) ([]*xray.ClientTraffic, error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	err := db.Model(xray.ClientTraffic{}).Where("inbound_id = ?", id).Find(&traffics).Error
	return traffics, err
}

func (s *InboundService) DelDepletedClients(id int) (err error) {
	db := database.GetDB()
	tx := db.Begin()
	defer func() {
		if err == nil {
			tx.Commit()
		} else {
			tx.Rollback()
		}
	}()

	whereText := "reset = 0 and inbound_id "
	if id < 0 {
		whereText += "> ?"
	} else {
		whereText += "= ?"
	}

	depletedClients := []xray.ClientTraffic{}
	err = db.Model(xray.ClientTraffic{}).Where(whereText+" and enable = ?", id, false).Select("inbound_id, GROUP_CONCAT(email) as email").Group("inbound_id").Find(&depletedClients).Error
	if err != nil {
		return err
	}

	for _, depletedClient := range depletedClients {
		emails := strings.Split(depletedClient.Email, ",")
		oldInbound, err := s.GetInbound(depletedClient.InboundId)
		if err != nil {
			return err
		}
		var oldSettings map[string]any
		err = json.Unmarshal([]byte(oldInbound.Settings), &oldSettings)
		if err != nil {
			return err
		}

		oldClients := oldSettings["clients"].([]any)
		var newClients []any
		for _, client := range oldClients {
			deplete := false
			c := client.(map[string]any)
			for _, email := range emails {
				if email == c["email"].(string) {
					deplete = true
					break
				}
			}
			if !deplete {
				newClients = append(newClients, client)
			}
		}
		if len(newClients) > 0 {
			oldSettings["clients"] = newClients

			newSettings, err := json.MarshalIndent(oldSettings, "", "  ")
			if err != nil {
				return err
			}

			oldInbound.Settings = string(newSettings)
			err = tx.Save(oldInbound).Error
			if err != nil {
				return err
			}
		} else {
			// Delete inbound if no client remains
			s.DelInbound(depletedClient.InboundId)
		}
	}

	// v36-clientsync: sum the depleted rows about to be deleted, so
	// each surviving inbound can be reduced by exactly that sum.
	type depletedSum struct {
		InboundId int
		Up        int64
		Down      int64
	}
	var depletedSums []depletedSum
	_ = db.Model(xray.ClientTraffic{}).Select("inbound_id, SUM(up) as up, SUM(down) as down").
		Where(whereText+" and enable = ?", id, false).Group("inbound_id").Find(&depletedSums).Error
	err = tx.Where(whereText+" and enable = ?", id, false).Delete(xray.ClientTraffic{}).Error
	if err != nil {
		return err
	}
	for _, sum := range depletedSums {
		// If the inbound itself was deleted above (no clients left),
		// there is nothing to subtract from; skip it.
		if _, err := s.GetInbound(sum.InboundId); err != nil {
			continue
		}
		if err := subtractFromInbound(tx, sum.InboundId, sum.Up, sum.Down); err != nil {
			return err
		}
	}

	return nil
}

func (s *InboundService) GetClientTrafficTgBot(tgId int64) ([]*xray.ClientTraffic, error) {
	db := database.GetDB()
	var inbounds []*model.Inbound

	// Retrieve inbounds where settings contain the given tgId
	err := db.Model(model.Inbound{}).Where("settings LIKE ?", fmt.Sprintf(`%%"tgId": %d%%`, tgId)).Find(&inbounds).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		logger.Errorf("Error retrieving inbounds with tgId %d: %v", tgId, err)
		return nil, err
	}

	var emails []string
	for _, inbound := range inbounds {
		clients, err := s.GetClients(inbound)
		if err != nil {
			logger.Errorf("Error retrieving clients for inbound %d: %v", inbound.Id, err)
			continue
		}
		for _, client := range clients {
			if client.TgID == tgId {
				emails = append(emails, client.Email)
			}
		}
	}

	var traffics []*xray.ClientTraffic
	err = db.Model(xray.ClientTraffic{}).Where("email IN ?", emails).Find(&traffics).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			logger.Warning("No ClientTraffic records found for emails:", emails)
			return nil, nil
		}
		logger.Errorf("Error retrieving ClientTraffic for emails %v: %v", emails, err)
		return nil, err
	}

	return traffics, nil
}

// GetClientTrafficByInboundEmail 取某入站下某客户端的行，不存在返回 (nil, nil)。
func (s *InboundService) GetClientTrafficByInboundEmail(inboundId int, email string) (*xray.ClientTraffic, error) {
	db := database.GetDB()
	var traffic xray.ClientTraffic
	err := db.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", inboundId, email).First(&traffic).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &traffic, nil
}

// v56-perinbound: 取某客户端的总量（所有入站之和）。单入站时与原来一致；
// 多入站时返回聚合行：up/down/all_time 为各行之和，其他字段取最近活跃
// 那行的值（其 InboundId 即该客户端最近走的入站，供设备限制等调用方用）。
func (s *InboundService) GetClientTrafficByEmail(email string) (traffic *xray.ClientTraffic, err error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic

	err = db.Model(xray.ClientTraffic{}).Where("email = ?", email).Order("last_online DESC").Find(&traffics).Error
	if err != nil {
		logger.Warningf("Error retrieving ClientTraffic with email %s: %v", email, err)
		return nil, err
	}
	if len(traffics) == 0 {
		return nil, nil
	}
	if len(traffics) == 1 {
		return traffics[0], nil
	}
	agg := *traffics[0]
	agg.Up, agg.Down, agg.AllTime = 0, 0, 0
	for _, t := range traffics {
		agg.Up += t.Up
		agg.Down += t.Down
		agg.AllTime += t.AllTime
	}
	return &agg, nil
}

// v56-perinbound: 手动设置某客户端的流量（总量）。把给定值记到该客户端
// 最近活跃的那一行，其他入站的行清零，并按行调整各自入站，保证
// 入站 == 名下客户端之和 与 客户端总量 == 给定值 同时成立。
// H1: 手动改流量必须按 (email, inbound_id) 定 scope。旧版只认 email，
// 取最近上线行写值、其余行清零，导致同名客户端在其他入站的流量丢失。
// 只更新匹配 (email, inbound_id) 的那一行，不动其他行、不清零其他行；
// 行不存在时返回错误，不静默成功；inboundId 缺失（<=0）也返回错误。
func (s *InboundService) UpdateClientTrafficByEmailAndInbound(email string, inboundId int, upload int64, download int64) error {
	if inboundId <= 0 {
		return common.NewError("inbound id is required")
	}
	if upload < 0 || download < 0 {
		return common.NewError("traffic values must not be negative")
	}
	db := database.GetDB()
	var row xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", inboundId, email).First(&row).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return common.NewErrorf("client traffic not found for email %s in inbound %d", email, inboundId)
		}
		logger.Warningf("Error updating ClientTraffic with email %s inbound %d: %v", email, inboundId, err)
		return err
	}
	tx := db.Begin()
	// 入站总量先扣旧值、再加新值，保持 入站 == 名下客户端之和。
	if err := subtractFromInbound(tx, inboundId, row.Up, row.Down); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Model(xray.ClientTraffic{}).
		Where("inbound_id = ? AND email = ?", inboundId, email).
		Updates(map[string]any{"up": upload, "down": download}).Error; err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Model(&model.Inbound{}).Where("id = ?", inboundId).Updates(map[string]any{
		"up":   gorm.Expr("up + ?", upload),
		"down": gorm.Expr("down + ?", download),
	}).Error; err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit().Error
}

func (s *InboundService) GetClientTrafficByID(id string) ([]xray.ClientTraffic, error) {
	db := database.GetDB()
	var traffics []xray.ClientTraffic

	err := db.Model(xray.ClientTraffic{}).Where(`email IN(
		SELECT JSON_EXTRACT(client.value, '$.email') as email
		FROM inbounds,
	  	JSON_EACH(JSON_EXTRACT(inbounds.settings, '$.clients')) AS client
		WHERE
	  	JSON_EXTRACT(client.value, '$.id') in (?)
		)`, id).Find(&traffics).Error

	if err != nil {
		logger.Debug(err)
		return nil, err
	}
	return traffics, err
}

func (s *InboundService) SearchClientTraffic(query string) (traffic *xray.ClientTraffic, err error) {
	db := database.GetDB()
	inbound := &model.Inbound{}
	traffic = &xray.ClientTraffic{}

	// Search for inbound settings that contain the query
	err = db.Model(model.Inbound{}).Where("settings LIKE ?", "%\""+query+"\"%").First(inbound).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			logger.Warningf("Inbound settings containing query %s not found: %v", query, err)
			return nil, err
		}
		logger.Errorf("Error searching for inbound settings with query %s: %v", query, err)
		return nil, err
	}

	traffic.InboundId = inbound.Id

	// Unmarshal settings to get clients
	settings := map[string][]model.Client{}
	if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
		logger.Errorf("Error unmarshalling inbound settings for inbound ID %d: %v", inbound.Id, err)
		return nil, err
	}

	clients := settings["clients"]
	for _, client := range clients {
		if (client.ID == query || client.Password == query) && client.Email != "" {
			traffic.Email = client.Email
			break
		}
	}

	if traffic.Email == "" {
		logger.Warningf("No client found with query %s in inbound ID %d", query, inbound.Id)
		return nil, gorm.ErrRecordNotFound
	}

	// Retrieve ClientTraffic based on the found (inbound, email).
	// v56-perinbound: 必须同时匹配入站 id，否则拿到的是该 email 在
	// 其他入站的行。
	err = db.Model(xray.ClientTraffic{}).Where("inbound_id = ? AND email = ?", traffic.InboundId, traffic.Email).First(traffic).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			logger.Warningf("ClientTraffic for email %s not found: %v", traffic.Email, err)
			return nil, err
		}
		logger.Errorf("Error retrieving ClientTraffic for email %s: %v", traffic.Email, err)
		return nil, err
	}

	return traffic, nil
}

// M1: 行键已改为 email#inboundId（见 clientIPsKey），不再是共享的原始
// email。仅 email 的调用方（面板旧接口、tgbot）不知道入站，无法精确定
// 位：先找遗留的原始键行（H4 改键之前的旧数据），找不到再把该 email
// 在各入站的后缀键行合并去重后返回（展示用）；要精确定位某入站请用
// GetInboundClientIpsByInbound。
func (s *InboundService) GetInboundClientIps(clientEmail string) (string, error) {
	db := database.GetDB()
	InboundClientIps := &model.InboundClientIps{}
	if err := db.Model(model.InboundClientIps{}).Where("client_email = ?", clientEmail).First(InboundClientIps).Error; err == nil {
		return InboundClientIps.Ips, nil
	}
	var rows []model.InboundClientIps
	if err := db.Model(model.InboundClientIps{}).Where("client_email LIKE ? ESCAPE '\\'", escapeLike(clientEmail)+"#%").Find(&rows).Error; err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", gorm.ErrRecordNotFound
	}
	seen := make(map[string]struct{})
	merged := make([]string, 0)
	for _, r := range rows {
		var ips []string
		if err := json.Unmarshal([]byte(r.Ips), &ips); err != nil {
			continue
		}
		for _, ip := range ips {
			if _, ok := seen[ip]; !ok {
				seen[ip] = struct{}{}
				merged = append(merged, ip)
			}
		}
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// M1: 精确定位某入站的 IP 记录行（后缀键 email#inboundId）。
func (s *InboundService) GetInboundClientIpsByInbound(clientEmail string, inboundId int) (string, error) {
	db := database.GetDB()
	InboundClientIps := &model.InboundClientIps{}
	err := db.Model(model.InboundClientIps{}).Where("client_email = ?", clientIPsKey(clientEmail, inboundId)).First(InboundClientIps).Error
	if err != nil {
		return "", err
	}
	return InboundClientIps.Ips, nil
}

// M1: 仅 email 的显式“清掉该客户端 IP 记录”操作（面板客户端弹窗、
// tgbot）。调用方只有 email，意图即针对该客户端本身，故清原始键行与
// 该 email 在全部入站的后缀键行。删某入站客户端时不要走这里，走
// DelClientIPs（按入站定 scope）。
func (s *InboundService) ClearClientIps(clientEmail string) error {
	db := database.GetDB()

	result := db.Model(model.InboundClientIps{}).
		Where("client_email = ? OR client_email LIKE ? ESCAPE '\\'", clientEmail, escapeLike(clientEmail)+"#%").
		Update("ips", "")
	err := result.Error
	if err != nil {
		return err
	}
	return nil
}

// M1: 只清 (email, inboundId) 对应的那一行（后缀键），不动该 email
// 在其他入站的行。
func (s *InboundService) ClearClientIpsByInbound(clientEmail string, inboundId int) error {
	db := database.GetDB()

	result := db.Model(model.InboundClientIps{}).
		Where("client_email = ?", clientIPsKey(clientEmail, inboundId)).
		Update("ips", "")
	err := result.Error
	if err != nil {
		return err
	}
	return nil
}

func (s *InboundService) SearchInbounds(query string) ([]*model.Inbound, error) {
	db := database.GetDB()
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Preload("ClientStats").Where("remark like ?", "%"+query+"%").Find(&inbounds).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return nil, err
	}
	return inbounds, nil
}

func (s *InboundService) MigrationRequirements() {
	db := database.GetDB()
	// v57-monthly: ensure monthly_reset / monthly_reset_last_date exist.
	// SQLite has no ADD COLUMN IF NOT EXISTS, so check PRAGMA table_info
	// first; v57 databases already have these columns and are untouched.
	// AutoMigrate also adds them, this is the idempotent belt-and-braces.
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{"monthly_reset", "ALTER TABLE client_traffics ADD COLUMN monthly_reset numeric DEFAULT 0"},
		{"monthly_reset_last_date", "ALTER TABLE client_traffics ADD COLUMN monthly_reset_last_date text"},
		{"manual_disabled", "ALTER TABLE client_traffics ADD COLUMN manual_disabled numeric DEFAULT 0"},
	} {
		var n int64
		if err := db.Raw("SELECT COUNT(*) FROM pragma_table_info('client_traffics') WHERE name = ?", col.name).Scan(&n).Error; err == nil && n == 0 {
			if err := db.Exec(col.ddl).Error; err != nil {
				logger.Warning("v57-monthly: add column failed:", col.name, err)
			}
		}
	}
	// apex86 stock backfill: a client disabled in BOTH settings and
	// client_traffics, not over its total and not expired, can only
	// have been switched off manually (auto-disable requires over
	// total or expiry; guard daily-disable leaves settings enable
	// true). Mark it manual so resets stop resurrecting it. Idempotent.
	nowMs := time.Now().Unix() * 1000
	if err := db.Exec(`
		UPDATE client_traffics SET manual_disabled = 1
		WHERE IFNULL(manual_disabled, 0) = 0 AND enable = 0
		  AND (total = 0 OR up + down < total)
		  AND (expiry_time = 0 OR expiry_time > ?)
		  AND EXISTS (
		    SELECT 1 FROM inbounds,
		      JSON_EACH(JSON_EXTRACT(inbounds.settings, '$.clients')) AS client
		    WHERE inbounds.id = client_traffics.inbound_id
		      AND JSON_EXTRACT(client.value, '$.email') = client_traffics.email
		      AND JSON_EXTRACT(client.value, '$.enable') = 0
		  )`, nowMs).Error; err != nil {
		logger.Warning("apex86: manual_disabled backfill failed:", err)
	}
	tx := db.Begin()
	var err error
	defer func() {
		if err == nil {
			tx.Commit()
		} else {
			tx.Rollback()
		}
	}()

	// Calculate and backfill all_time from up+down for inbounds and clients
	err = tx.Exec(`
		UPDATE inbounds
		SET all_time = IFNULL(up, 0) + IFNULL(down, 0)
		WHERE IFNULL(all_time, 0) = 0 AND (IFNULL(up, 0) + IFNULL(down, 0)) > 0
	`).Error
	if err != nil {
		return
	}
	err = tx.Exec(`
		UPDATE client_traffics
		SET all_time = IFNULL(up, 0) + IFNULL(down, 0)
		WHERE IFNULL(all_time, 0) = 0 AND (IFNULL(up, 0) + IFNULL(down, 0)) > 0
	`).Error

	if err != nil {
		return
	}

	// Fix inbounds based problems
	var inbounds []*model.Inbound
	err = tx.Model(model.Inbound{}).Where("protocol IN (?)", []string{"vmess", "vless", "trojan"}).Find(&inbounds).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return
	}
	for inbound_index := range inbounds {
		settings := map[string]any{}
		json.Unmarshal([]byte(inbounds[inbound_index].Settings), &settings)
		clients, ok := settings["clients"].([]any)
		if ok {
			// Fix Client configuration problems
			var newClients []any
			for client_index := range clients {
				c := clients[client_index].(map[string]any)

				// Add email='' if it is not exists
				if _, ok := c["email"]; !ok {
					c["email"] = ""
				}

				// Convert string tgId to int64
				if _, ok := c["tgId"]; ok {
					var tgId any = c["tgId"]
					if tgIdStr, ok2 := tgId.(string); ok2 {
						tgIdInt64, err := strconv.ParseInt(strings.ReplaceAll(tgIdStr, " ", ""), 10, 64)
						if err == nil {
							c["tgId"] = tgIdInt64
						}
					}
				}

				// Remove "flow": "xtls-rprx-direct"
				if _, ok := c["flow"]; ok {
					if c["flow"] == "xtls-rprx-direct" {
						c["flow"] = ""
					}
				}
				// Backfill created_at and updated_at
				if _, ok := c["created_at"]; !ok {
					c["created_at"] = time.Now().Unix() * 1000
				}
				c["updated_at"] = time.Now().Unix() * 1000

				// 中文注释: 回填 speedLimit，如果不存在设为 0，确保旧数据有字段，避免显示和配置问题
				if _, ok := c["speedLimit"]; !ok {
					c["speedLimit"] = 0
				}
				// 中文注释: 回填 quotaThrottle（缺字段默认开=true）与 quotaSpeed（缺字段默认 0=用默认 1024），
				// 确保旧客户端有字段，避免保存后丢字段或被误关（client-guard 缺字段默认开）。
				if _, ok := c["quotaThrottle"]; !ok {
					c["quotaThrottle"] = true
				}
				if _, ok := c["quotaSpeed"]; !ok {
					c["quotaSpeed"] = 0
				}

				newClients = append(newClients, any(c))
			}
			settings["clients"] = newClients
			modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
			if err != nil {
				return
			}

			inbounds[inbound_index].Settings = string(modifiedSettings)
		}

		// Add client traffic row for all clients which has email
		modelClients, err := s.GetClients(inbounds[inbound_index])
		if err != nil {
			return
		}
		for _, modelClient := range modelClients {
			if len(modelClient.Email) > 0 {
				var count int64
				tx.Model(xray.ClientTraffic{}).Where("email = ?", modelClient.Email).Count(&count)
				if count == 0 {
					s.AddClientStat(tx, inbounds[inbound_index].Id, &modelClient)
				}
			}
		}
	}
	tx.Save(inbounds)

	// Remove orphaned traffics
	tx.Where("inbound_id = 0").Delete(xray.ClientTraffic{})

	// Migrate old MultiDomain to External Proxy
	var externalProxy []struct {
		Id             int
		Port           int
		StreamSettings []byte
	}
	err = tx.Raw(`select id, port, stream_settings
	from inbounds
	WHERE protocol in ('vmess','vless','trojan')
	  AND json_extract(stream_settings, '$.security') = 'tls'
	  AND json_extract(stream_settings, '$.tlsSettings.settings.domains') IS NOT NULL`).Scan(&externalProxy).Error
	if err != nil || len(externalProxy) == 0 {
		return
	}

	for _, ep := range externalProxy {
		var reverses any
		var stream map[string]any
		json.Unmarshal(ep.StreamSettings, &stream)
		if tlsSettings, ok := stream["tlsSettings"].(map[string]any); ok {
			if settings, ok := tlsSettings["settings"].(map[string]any); ok {
				if domains, ok := settings["domains"].([]any); ok {
					for _, domain := range domains {
						if domainMap, ok := domain.(map[string]any); ok {
							domainMap["forceTls"] = "same"
							domainMap["port"] = ep.Port
							domainMap["dest"] = domainMap["domain"].(string)
							delete(domainMap, "domain")
						}
					}
				}
				reverses = settings["domains"]
				delete(settings, "domains")
			}
		}
		stream["externalProxy"] = reverses
		newStream, _ := json.MarshalIndent(stream, " ", "  ")
		tx.Model(model.Inbound{}).Where("id = ?", ep.Id).Update("stream_settings", newStream)
	}

	err = tx.Raw(`UPDATE inbounds
	SET tag = REPLACE(tag, '0.0.0.0:', '')
	WHERE INSTR(tag, '0.0.0.0:') > 0;`).Error
	if err != nil {
		return
	}
}

func (s *InboundService) MigrateDB() {
	s.MigrationRequirements()
	s.MigrationSplitClientTrafficsByInbound()
	s.MigrationRemoveOrphanedTraffics()
}

func (s *InboundService) GetOnlineClients() []string {
	return p.GetOnlineClients()
}

func (s *InboundService) GetClientsLastOnline() (map[string]int64, error) {
	db := database.GetDB()
	var rows []xray.ClientTraffic
	// v56-perinbound: 同一 email 有多行时取最近一次在线（MAX）。
	err := db.Model(&xray.ClientTraffic{}).Select("email, MAX(last_online) as last_online").Group("email").Find(&rows).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return nil, err
	}
	result := make(map[string]int64, len(rows))
	for _, r := range rows {
		result[r.Email] = r.LastOnline
	}
	return result, nil
}

func (s *InboundService) FilterAndSortClientEmails(emails []string) ([]string, []string, error) {
	db := database.GetDB()

	// Step 1: Get ClientTraffic records for emails in the input list
	var clients []xray.ClientTraffic
	err := db.Where("email IN ?", emails).Find(&clients).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return nil, nil, err
	}

	// v56-perinbound: 同一 email 可能有多行（多个入站），先按 email 聚合
	// 总量再排序，避免同一 email 在结果里出现多次。
	agg := make(map[string]int64, len(clients))
	for _, client := range clients {
		agg[client.Email] += client.Up + client.Down
	}
	type emailTotal struct {
		email string
		total int64
	}
	sorted := make([]emailTotal, 0, len(agg))
	for e, t := range agg {
		sorted = append(sorted, emailTotal{e, t})
	}

	// Step 2: Sort clients by (Up + Down) descending
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].total > sorted[j].total
	})

	// Step 3: Extract sorted valid emails and track found ones
	validEmails := make([]string, 0, len(sorted))
	found := make(map[string]bool)
	for _, kv := range sorted {
		validEmails = append(validEmails, kv.email)
		found[kv.email] = true
	}

	// Step 4: Identify emails that were not found in the database
	extraEmails := make([]string, 0)
	for _, email := range emails {
		if !found[email] {
			extraEmails = append(extraEmails, email)
		}
	}

	return validEmails, extraEmails, nil
}
