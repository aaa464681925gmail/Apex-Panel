package job

import (
	"encoding/json"
	"x-ui/logger"
	"x-ui/web/service"
	"x-ui/xray"

	"github.com/valyala/fasthttp"
)

type XrayTrafficJob struct {
	settingService  service.SettingService
	xrayService     service.XrayService
	inboundService  service.InboundService
	outboundService service.OutboundService
	// v58 (bug 6): xray GetTraffic(reset=true) 取数即清零其内部计数器，
	// 若随后写库失败，该 10 秒窗口的增量过去会永久丢失。这里把写库
	// 失败的增量暂存起来，下轮与新取到的增量合并后重试；只有写库成功
	// 才清空。入站/出站两侧独立暂存：入站写成功、出站写失败时，只重
	// 试出站那份，不会把入站的量记两遍。进程重启会丢弃暂存（内存态），
	// 与旧行为的丢失面相同，但正常运行中 DB 短暂失败不再丢数。
	pendingInboundTraffics  []*xray.Traffic
	pendingInboundClients   []*xray.ClientTraffic
	pendingOutboundTraffics []*xray.Traffic
	pendingOutboundClients  []*xray.ClientTraffic
}

func NewXrayTrafficJob() *XrayTrafficJob {
	return new(XrayTrafficJob)
}

// mergeTraffics 按 tag 合并两批入站/出站增量（上行/下行相加）。
func mergeTraffics(a, b []*xray.Traffic) []*xray.Traffic {
	merged := make(map[string]*xray.Traffic, len(a)+len(b))
	order := make([]string, 0, len(a)+len(b))
	add := func(t *xray.Traffic) {
		if t == nil {
			return
		}
		if m, ok := merged[t.Tag]; ok {
			m.Up += t.Up
			m.Down += t.Down
			return
		}
		cp := *t
		merged[t.Tag] = &cp
		order = append(order, t.Tag)
	}
	for _, t := range a {
		add(t)
	}
	for _, t := range b {
		add(t)
	}
	out := make([]*xray.Traffic, 0, len(order))
	for _, tag := range order {
		out = append(out, merged[tag])
	}
	return out
}

// mergeClientTraffics 按 email 合并两批客户端增量（上行/下行相加）。
func mergeClientTraffics(a, b []*xray.ClientTraffic) []*xray.ClientTraffic {
	merged := make(map[string]*xray.ClientTraffic, len(a)+len(b))
	order := make([]string, 0, len(a)+len(b))
	add := func(t *xray.ClientTraffic) {
		if t == nil {
			return
		}
		if m, ok := merged[t.Email]; ok {
			m.Up += t.Up
			m.Down += t.Down
			return
		}
		cp := *t
		merged[t.Email] = &cp
		order = append(order, t.Email)
	}
	for _, t := range a {
		add(t)
	}
	for _, t := range b {
		add(t)
	}
	out := make([]*xray.ClientTraffic, 0, len(order))
	for _, email := range order {
		out = append(out, merged[email])
	}
	return out
}

func (j *XrayTrafficJob) Run() {
	if !j.xrayService.IsXrayRunning() {
		return
	}
	// v56-perinbound: 先刷新 access log 归属（email -> 入站 tag），
	// 再取 10 秒增量并入库，增量按归属记到对应入站的客户端行。
	service.RefreshTrafficAttribution()
	traffics, clientTraffics, err := j.xrayService.GetXrayTraffic()
	if err != nil {
		return
	}
	// v58 (bug 6): 上轮写库失败暂存的增量先合并进来一起写；写成功才清空。
	inTraffics := mergeTraffics(j.pendingInboundTraffics, traffics)
	inClients := mergeClientTraffics(j.pendingInboundClients, clientTraffics)
	err, needRestart0 := j.inboundService.AddTraffic(inTraffics, inClients)
	if err != nil {
		logger.Warning("add inbound traffic failed:", err)
		j.pendingInboundTraffics, j.pendingInboundClients = inTraffics, inClients
	} else {
		j.pendingInboundTraffics, j.pendingInboundClients = nil, nil
	}
	outTraffics := mergeTraffics(j.pendingOutboundTraffics, traffics)
	outClients := mergeClientTraffics(j.pendingOutboundClients, clientTraffics)
	err, needRestart1 := j.outboundService.AddTraffic(outTraffics, outClients)
	if err != nil {
		logger.Warning("add outbound traffic failed:", err)
		j.pendingOutboundTraffics, j.pendingOutboundClients = outTraffics, outClients
	} else {
		j.pendingOutboundTraffics, j.pendingOutboundClients = nil, nil
	}
	if ExternalTrafficInformEnable, err := j.settingService.GetExternalTrafficInformEnable(); ExternalTrafficInformEnable {
		j.informTrafficToExternalAPI(traffics, clientTraffics)
	} else if err != nil {
		logger.Warning("get ExternalTrafficInformEnable failed:", err)
	}
	if needRestart0 || needRestart1 {
		j.xrayService.SetToNeedRestart()
	}
}

func (j *XrayTrafficJob) informTrafficToExternalAPI(inboundTraffics []*xray.Traffic, clientTraffics []*xray.ClientTraffic) {
	informURL, err := j.settingService.GetExternalTrafficInformURI()
	if err != nil {
		logger.Warning("get ExternalTrafficInformURI failed:", err)
		return
	}
	// 方案3：上报给外部的客户端邮箱剥后缀（对外口径永远是原邮箱；
	// 同名在两个入站时上报两条同名记录，分别对应各入站的量）。
	stripped := make([]*xray.ClientTraffic, 0, len(clientTraffics))
	for _, ct := range clientTraffics {
		cp := *ct
		cp.Email = xray.StripXrayEmailSuffix(cp.Email)
		stripped = append(stripped, &cp)
	}
	requestBody, err := json.Marshal(map[string]any{"clientTraffics": stripped, "inboundTraffics": inboundTraffics})
	if err != nil {
		logger.Warning("parse client/inbound traffic failed:", err)
		return
	}
	request := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(request)
	request.Header.SetMethod("POST")
	request.Header.SetContentType("application/json; charset=UTF-8")
	request.SetBody([]byte(requestBody))
	request.SetRequestURI(informURL)
	response := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(response)
	if err := fasthttp.Do(request, response); err != nil {
		logger.Warning("POST ExternalTrafficInformURI failed:", err)
	}
}
