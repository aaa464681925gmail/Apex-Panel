package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"x-ui/logger"
)

// v17: Hysteria2 port-hopping, REPLACING the v9/v15 system entirely.
// There is no second, competing hopping system in v17: the fixed
// 20000-50000-only DNAT, the old HopRule(port,action) signature and the
// old hop modal are gone. The only hopping path is this file, driven
// from the Hysteria2 inbound form's Hop Ports field.
//
// Model (hcloudlab Hysteria2-Hop, adapted to a panel backend):
//   - xray listens on ONE main port only. Xray-core's hysteria inbound
//     has no native range listening, no obfs/masquerade/hopInterval
//     field in its schema (v1.260327.0) — do not add those fields.
//   - Hop Ports is a user-configurable UDP range, e.g. 20000-50000.
//     Default 20000-50000, interval 30s (client-side rotation; the
//     firewall does not enforce the interval, it is shown in the
//     modal and carried in the link/config so panel, server rule and
//     client parameters stay consistent).
//   - One-click apply (panel only, never automatic on create/update)
//     creates DNAT range -> main port (iptables, plus ip6tables and
//     nftables handling where present), adds UFW UDP allow for BOTH
//     the range AND the main port when UFW is present, persists, and
//     writes a state file so status/update/delete know the range
//     that was actually applied (the DB has no hop-range field).
//   - Apply is idempotent: apply x3 must not duplicate a rule.
//   - Apply refuses when a conflicting DNAT/redirect rule exists
//     (same range to a different port, or a rule that hijacks the
//     main port), instead of silently overwriting it.
//   - Status checks DNAT + UFW without changing anything.
//   - Update removes the old range/port rules and applies the new
//     ones; delete cleanup removes DNAT + UFW rules for the applied
//     range. Old v9/v15 rules (fixed 20000-50000) are NOT auto-
//     migrated: they must be removed once via HopRemove with the
//     old range (the controller defaults a missing range to
//     20000-50000 for exactly this migration), then re-applied
//     through the new one-click. Existing Hysteria2 inbounds keep
//     loading unchanged (protocol hysteria, clients[].auth, TLS
//     CN www.bing.com, alpn h3) — only their hopping must be
//     re-applied via the new path.

const (
	DefaultHopStart    = 20000
	DefaultHopEnd      = 50000
	DefaultHopInterval = 30
	HopStateDir        = "/etc/x-ui/hop"
)

type HopConfig struct {
	Port        int `json:"port"`
	Start       int `json:"start"`
	End         int `json:"end"`
	IntervalSec int `json:"intervalSec"`
}

func (c HopConfig) RangeString() string { return fmt.Sprintf("%d-%d", c.Start, c.End) }
func (c HopConfig) IPTRange() string    { return fmt.Sprintf("%d:%d", c.Start, c.End) }

func DefaultHopConfig(port int) HopConfig {
	return HopConfig{Port: port, Start: DefaultHopStart, End: DefaultHopEnd, IntervalSec: DefaultHopInterval}
}

func ParseHopRange(s string) (int, int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return DefaultHopStart, DefaultHopEnd, nil
	}
	parts := strings.Split(s, "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid Hop Ports %q: expected START-END, e.g. 20000-50000", s)
	}
	start, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	end, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || start < 1 || end > 65535 || start >= end {
		return 0, 0, fmt.Errorf("invalid Hop Ports %q: range must be START<END within 1-65535", s)
	}
	if end-start < 99 {
		return 0, 0, fmt.Errorf("invalid Hop Ports %q: range too small (need at least 100 ports)", s)
	}
	return start, end, nil
}

// ValidateHopConfig 只校验不回写：参数是值传递，IntervalSec=0 时在这里
// 补的默认值传不回调用方（controller 也在调用本函数，签名不能只改
// 本文件），所以本文件内的调用方须先经 normalizeHopConfig 补默认值，
// 否则结果/状态里 Interval 会是 0、写进 state 文件的也是 0。
func normalizeHopConfig(c HopConfig) HopConfig {
	if c.IntervalSec == 0 {
		c.IntervalSec = DefaultHopInterval
	}
	return c
}

func ValidateHopConfig(c HopConfig) error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid main port: %d", c.Port)
	}
	if c.Start < 1 || c.End > 65535 || c.Start >= c.End || c.End-c.Start < 99 {
		return fmt.Errorf("invalid Hop Ports %d-%d", c.Start, c.End)
	}
	if c.IntervalSec == 0 {
		c.IntervalSec = DefaultHopInterval
	}
	if c.IntervalSec < 5 || c.IntervalSec > 120 {
		return fmt.Errorf("invalid hop interval %d: must be 5-120 seconds", c.IntervalSec)
	}
	return nil
}

type HopResult struct {
	Backend    string   `json:"backend"`
	Applied    bool     `json:"applied"`
	Already    bool     `json:"already"`
	Persisted  string   `json:"persisted"`
	Command    string   `json:"command"`
	Output     string   `json:"output"`
	PersistCmd string   `json:"persistCmd"`
	Port       int      `json:"port"`
	Start      int      `json:"start"`
	End        int      `json:"end"`
	Interval   int      `json:"intervalSec"`
	UFW        string   `json:"ufw"`
	IPv6       string   `json:"ipv6"`
	Conflicts  []string `json:"conflicts,omitempty"`
	Details    []string `json:"details,omitempty"`
}

type HopStatus struct {
	Port       int    `json:"port"`
	Start      int    `json:"start"`
	End        int    `json:"end"`
	Interval   int    `json:"intervalSec"`
	DNATv4     bool   `json:"dnatV4"`
	DNATv6     bool   `json:"dnatV6"`
	UFWRange   bool   `json:"ufwRange"`
	UFWPort    bool   `json:"ufwPort"`
	UFWPresent bool   `json:"ufwPresent"`
	HasState   bool   `json:"hasState"`
	OK         bool   `json:"ok"`
	Detail     string `json:"detail"`
}

func runCmd(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func which(name string) bool { _, err := exec.LookPath(name); return err == nil }

func hopStatePath(port int) string {
	return filepath.Join(HopStateDir, fmt.Sprintf("hop-%d.json", port))
}

func writeHopState(c HopConfig) {
	_ = os.MkdirAll(HopStateDir, 0700)
	b, _ := json.Marshal(c)
	_ = os.WriteFile(hopStatePath(c.Port), b, 0600)
}

func readHopState(port int) (HopConfig, bool) {
	b, err := os.ReadFile(hopStatePath(port))
	if err != nil {
		return HopConfig{}, false
	}
	var c HopConfig
	if json.Unmarshal(b, &c) != nil {
		return HopConfig{}, false
	}
	return c, true
}

func removeHopState(port int) { _ = os.Remove(hopStatePath(port)) }

// --- DNAT rule discovery / conflict detection ---

type dnatRule struct {
	Family string // "v4" or "v6"
	Range  string // "20000-50000" or "443"
	Dest   int
	Raw    string
}

func parsePortRange(s string) (int, int) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "-") {
		p := strings.SplitN(s, "-", 2)
		a, _ := strconv.Atoi(p[0])
		b, _ := strconv.Atoi(p[1])
		return a, b
	}
	if strings.Contains(s, ":") {
		p := strings.SplitN(s, ":", 2)
		a, _ := strconv.Atoi(p[0])
		b, _ := strconv.Atoi(p[1])
		return a, b
	}
	a, _ := strconv.Atoi(s)
	return a, a
}

func rangesOverlap(a1, a2, b1, b2 int) bool { return a1 <= b2 && b1 <= a2 }

// listDNATRules returns every DNAT/redirect rule found, without changing anything.
func listDNATRules(ctx context.Context) []dnatRule {
	var out []dnatRule
	if which("iptables") {
		if s, err := runCmd(ctx, "iptables", "-t", "nat", "-S", "PREROUTING"); err == nil {
			out = append(out, parseIptablesDNAT(s, "v4")...)
		}
	}
	if which("ip6tables") {
		if s, err := runCmd(ctx, "ip6tables", "-t", "nat", "-S", "PREROUTING"); err == nil {
			out = append(out, parseIptablesDNAT(s, "v6")...)
		}
	}
	if which("nft") {
		if s, err := runCmd(ctx, "nft", "list", "ruleset"); err == nil {
			out = append(out, parseNftDNAT(s)...)
		}
	}
	return out
}

func parseIptablesDNAT(s, family string) []dnatRule {
	var out []dnatRule
	for _, line := range strings.Split(s, "\n") {
		if !strings.Contains(line, "DNAT") {
			continue
		}
		f := strings.Fields(line)
		var dport, dest string
		for i, tok := range f {
			if tok == "--dport" && i+1 < len(f) {
				dport = f[i+1]
			}
			if tok == "--to-destination" && i+1 < len(f) {
				dest = f[i+1]
			}
		}
		if dport == "" || dest == "" {
			continue
		}
		dest = strings.TrimPrefix(dest, ":")
		if idx := strings.LastIndex(dest, ":"); idx >= 0 {
			dest = dest[idx+1:]
		}
		p, _ := strconv.Atoi(dest)
		out = append(out, dnatRule{Family: family, Range: strings.ReplaceAll(dport, ":", "-"), Dest: p, Raw: line})
	}
	return out
}

// parseNftDNAT 解析 `nft list ruleset` 输出里的 DNAT 规则。
// 家族判定不能只看规则行本身：ip6 表的规则行通常不带 ip6 字样
// （"udp dport 20000-50000 dnat to :49894"），家族在外层的
// "table ip6 nat {" 头里，必须跟踪表上下文；行内的 ip/ip6 匹配
// （inet 表）与 "dnat ip6 to" 形式则以行内为准。
// 目标地址有三种写法都要认：":49894"、"1.2.3.4:49894"、
// "[::1]:49894"——旧解析只认冒号开头的，后两种整条漏掉，
// 冲突检测会把别人的 DNAT 当不存在。
func parseNftDNAT(s string) []dnatRule {
	var out []dnatRule
	tableFam := "" // 当前 table 头声明的家族：v4 / v6 / inet / ""
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "table ") {
			f := strings.Fields(trimmed)
			tableFam = ""
			if len(f) >= 2 {
				switch f[1] {
				case "ip":
					tableFam = "v4"
				case "ip6":
					tableFam = "v6"
				case "inet":
					tableFam = "inet"
				}
			}
			continue
		}
		if !strings.Contains(line, "dnat") {
			continue
		}
		f := strings.Fields(line)
		var dport, dest string
		fam := tableFam
		for i, tok := range f {
			switch tok {
			case "ip":
				// 行内匹配 "ip daddr ..."（inet 表）：只在 dnat 之前认，
				// dnat 之后的 ip 由下面 dnat 分支处理。
				if dest == "" && (fam == "inet" || fam == "") {
					fam = "v4"
				}
			case "ip6":
				if dest == "" && (fam == "inet" || fam == "") {
					fam = "v6"
				}
			case "dport":
				if i+1 < len(f) {
					dport = strings.Trim(f[i+1], "{},")
					if dport == "" && i+2 < len(f) {
						// dport { 20000-50000 } 集合写法
						dport = strings.Trim(f[i+2], "{},")
					}
				}
			case "dnat":
				// 形式：dnat to DEST / dnat ip to DEST / dnat ip6 to DEST
				j := i + 1
				if j < len(f) && (f[j] == "ip" || f[j] == "ip6") {
					if f[j] == "ip6" {
						fam = "v6"
					} else {
						fam = "v4"
					}
					j++
				}
				if j < len(f) && f[j] == "to" {
					j++
				}
				if j < len(f) {
					dest = strings.Trim(f[j], ",;")
				}
			}
		}
		if dport == "" || dest == "" {
			continue
		}
		// dest 取最后一个冒号之后的端口部分，兼容 :port / IPv4:port /
		// [IPv6]:port；无端口（只改地址）时端口不可知，跳过。
		idx := strings.LastIndex(dest, ":")
		if idx < 0 {
			continue
		}
		p, err := strconv.Atoi(dest[idx+1:])
		if err != nil || p <= 0 {
			continue
		}
		if fam == "" || fam == "inet" {
			// 无表上下文/混合表且行内没声明：按目标地址形态推断。
			if strings.HasPrefix(dest, "[") {
				fam = "v6"
			} else {
				fam = "v4"
			}
		}
		out = append(out, dnatRule{Family: fam, Range: dport, Dest: p, Raw: trimmed})
	}
	return out
}

// HopConflicts returns human-readable conflicts for cfg, or nil if clean.
// A rule is NOT a conflict if it is exactly our rule (same range+dest).
// It IS a conflict if it DNATs our range to another port, DNATs our main
// port elsewhere, or DNATs a different range to our main port (stale rule).
// v21: listDNATRules reads BOTH iptables and the nft ruleset, and on
// iptables-nft systems the nft ruleset is the SAME rules in a second
// representation. Reporting each representation separately made one
// stale rule look like 3-5 conflicts in the phone toast. Dedup by
// family+range+dest so each real rule is reported once.
// v21: a rule DNATing to the SAME main port is not a conflict, even
// with a different range (e.g. an old wider range to the same port):
// applying our exact range to the same destination is harmless, and
// iptablesApply is itself idempotent for the exact rule. Only a rule
// DNATing an overlapping range (or the main port itself) to a
// DIFFERENT port is a conflict, and it is reported once, never
// silently overwritten.
func HopConflicts(ctx context.Context, cfg HopConfig) []string {
	var conflicts []string
	seen := map[string]bool{}
	for _, r := range listDNATRules(ctx) {
		key := r.Family + "|" + r.Range + "|" + strconv.Itoa(r.Dest)
		if seen[key] {
			continue
		}
		seen[key] = true
		rs, re := parsePortRange(r.Range)
		if r.Dest == cfg.Port {
			continue
		}
		if rangesOverlap(rs, re, cfg.Start, cfg.End) {
			conflicts = append(conflicts, fmt.Sprintf("%s DNAT %s -> %d (%s)", r.Family, r.Range, r.Dest, r.Raw))
			continue
		}
		if rs <= cfg.Port && cfg.Port <= re {
			conflicts = append(conflicts, fmt.Sprintf("%s DNAT %s -> %d hijacks main port %d (%s)", r.Family, r.Range, r.Dest, cfg.Port, r.Raw))
			continue
		}
	}
	return conflicts
}

// ReadHopState is the exported form of readHopState, for the hop
// controller's remove path: a delete must clean the range that was
// actually applied (state file), not a caller-supplied default.
func ReadHopState(port int) (HopConfig, bool) { return readHopState(port) }

// --- per-backend DNAT helpers (idempotent) ---

func iptablesHas(ctx context.Context, bin string, cfg HopConfig) bool {
	_, err := runCmd(ctx, bin, "-t", "nat", "-C", "PREROUTING", "-p", "udp", "--dport", cfg.IPTRange(), "-j", "DNAT", "--to-destination", ":"+strconv.Itoa(cfg.Port))
	return err == nil
}

func iptablesApply(ctx context.Context, bin string, cfg HopConfig) (bool, string, error) {
	if iptablesHas(ctx, bin, cfg) {
		return true, "already present", nil
	}
	out, err := runCmd(ctx, bin, "-t", "nat", "-A", "PREROUTING", "-p", "udp", "--dport", cfg.IPTRange(), "-j", "DNAT", "--to-destination", ":"+strconv.Itoa(cfg.Port))
	if err != nil {
		return false, out, fmt.Errorf("%s add failed: %v: %s", bin, err, out)
	}
	return false, out, nil
}

func iptablesRemove(ctx context.Context, bin string, cfg HopConfig) (bool, string, error) {
	if !iptablesHas(ctx, bin, cfg) {
		return true, "not present", nil
	}
	out, err := runCmd(ctx, bin, "-t", "nat", "-D", "PREROUTING", "-p", "udp", "--dport", cfg.IPTRange(), "-j", "DNAT", "--to-destination", ":"+strconv.Itoa(cfg.Port))
	if err != nil {
		return false, out, fmt.Errorf("%s delete failed: %v: %s", bin, err, out)
	}
	return false, out, nil
}

func nftHandle(ctx context.Context, table string, cfg HopConfig) string {
	listOut, _ := runCmd(ctx, "nft", "-a", "list", "chain", table, "nat", "prerouting")
	for _, line := range strings.Split(listOut, "\n") {
		if strings.Contains(line, "udp dport "+cfg.RangeString()) && strings.Contains(line, "dnat to :"+strconv.Itoa(cfg.Port)) {
			if idx := strings.LastIndex(line, "handle "); idx >= 0 {
				// "handle " 后可能什么都没有（输出截断/格式变化），
				// 裸 Fields(...)[0] 会 panic。
				if fields := strings.Fields(line[idx+len("handle "):]); len(fields) > 0 {
					return fields[0]
				}
			}
		}
	}
	return ""
}

func nftApply(ctx context.Context, table string, cfg HopConfig) (bool, string, error) {
	if h := nftHandle(ctx, table, cfg); h != "" {
		return true, "already present, handle " + h, nil
	}
	_, _ = runCmd(ctx, "nft", "add", "table", table, "nat")
	_, _ = runCmd(ctx, "nft", "add", "chain", table, "nat", "prerouting", "{", "type", "nat", "hook", "prerouting", "priority", "-100;", "}")
	out, err := runCmd(ctx, "nft", "add", "rule", table, "nat", "prerouting", "udp", "dport", cfg.RangeString(), "dnat", "to", ":"+strconv.Itoa(cfg.Port))
	if err != nil {
		return false, out, fmt.Errorf("nft add failed: %v: %s", err, out)
	}
	return false, out, nil
}

func nftRemove(ctx context.Context, table string, cfg HopConfig) (bool, string, error) {
	h := nftHandle(ctx, table, cfg)
	if h == "" {
		return true, "not present", nil
	}
	out, err := runCmd(ctx, "nft", "delete", "rule", table, "nat", "prerouting", "handle", h)
	if err != nil {
		return false, out, fmt.Errorf("nft delete failed: %v: %s", err, out)
	}
	return false, out, nil
}

// --- UFW ---

// ufwHas 精确匹配 ufw status 每行首列的规则规格（如 "20000-50000/udp"
// 或 "49894/udp"）。子串匹配会误判："443/udp" 是 "1443/udp" 的子串，
// 别人放行的 1443 会被当成我们的 443 已放行而跳过添加。
func ufwHas(ctx context.Context, spec string) bool {
	out, err := runCmd(ctx, "ufw", "status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == spec {
			return true
		}
	}
	return false
}

func ufwAllow(ctx context.Context, cfg HopConfig) (string, []string) {
	if !which("ufw") {
		return "absent", nil
	}
	var details []string
	for _, spec := range []string{cfg.RangeString() + "/udp", strconv.Itoa(cfg.Port) + "/udp"} {
		if ufwHas(ctx, spec) {
			details = append(details, "ufw already allows "+spec)
			continue
		}
		out, err := runCmd(ctx, "ufw", "allow", spec)
		if err != nil {
			details = append(details, "ufw allow "+spec+" failed: "+out)
		} else {
			details = append(details, "ufw allow "+spec+": "+out)
		}
	}
	return "present", details
}

func ufwDelete(ctx context.Context, cfg HopConfig) []string {
	if !which("ufw") {
		return nil
	}
	var details []string
	for _, spec := range []string{cfg.RangeString() + "/udp", strconv.Itoa(cfg.Port) + "/udp"} {
		if !ufwHas(ctx, spec) {
			continue
		}
		out, err := runCmd(ctx, "ufw", "--force", "delete", "allow", spec)
		if err != nil {
			details = append(details, "ufw delete "+spec+" failed: "+out)
		} else {
			details = append(details, "ufw delete "+spec+": "+out)
		}
	}
	return details
}

func persist(ctx context.Context) (string, string) {
	if which("netfilter-persistent") {
		out, err := runCmd(ctx, "netfilter-persistent", "save")
		if err == nil {
			return "yes", "netfilter-persistent save"
		}
		return "no", "netfilter-persistent save failed: " + out
	}
	return "manual:nft list ruleset > /etc/nftables.conf", "nft list ruleset > /etc/nftables.conf"
}

// CheckHopStatus checks without changing anything.
func CheckHopStatus(cfg HopConfig) (*HopStatus, error) {
	cfg = normalizeHopConfig(cfg)
	if err := ValidateHopConfig(cfg); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st := &HopStatus{Port: cfg.Port, Start: cfg.Start, End: cfg.End, Interval: cfg.IntervalSec}
	_, st.HasState = readHopState(cfg.Port)
	if which("iptables") {
		st.DNATv4 = iptablesHas(ctx, "iptables", cfg)
	}
	if which("ip6tables") {
		st.DNATv6 = iptablesHas(ctx, "ip6tables", cfg)
	}
	if !which("iptables") && which("nft") {
		st.DNATv4 = nftHandle(ctx, "ip", cfg) != ""
		st.DNATv6 = nftHandle(ctx, "ip6", cfg) != ""
	}
	if which("ufw") {
		st.UFWPresent = true
		st.UFWRange = ufwHas(ctx, cfg.RangeString()+"/udp")
		st.UFWPort = ufwHas(ctx, strconv.Itoa(cfg.Port)+"/udp")
	}
	st.OK = st.DNATv4 && (!st.UFWPresent || (st.UFWRange && st.UFWPort))
	if st.OK {
		st.Detail = "STATUS: PASS"
	} else {
		st.Detail = fmt.Sprintf("STATUS: FAIL dnatV4=%v dnatV6=%v ufwRange=%v ufwPort=%v", st.DNATv4, st.DNATv6, st.UFWRange, st.UFWPort)
	}
	return st, nil
}

// HopApply is the ONLY one-click apply in v17.
func HopApply(cfg HopConfig) (*HopResult, error) {
	cfg = normalizeHopConfig(cfg)
	if err := ValidateHopConfig(cfg); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if conflicts := HopConflicts(ctx, cfg); len(conflicts) > 0 {
		return &HopResult{Port: cfg.Port, Start: cfg.Start, End: cfg.End, Interval: cfg.IntervalSec, Conflicts: conflicts}, fmt.Errorf("conflicting DNAT rule(s) present, refusing to overwrite: %s; remove the conflicting rule first", strings.Join(conflicts, "; "))
	}
	res := &HopResult{Port: cfg.Port, Start: cfg.Start, End: cfg.End, Interval: cfg.IntervalSec, Already: true}
	backend := ""
	if which("iptables") {
		backend = "iptables"
		already, out, err := iptablesApply(ctx, "iptables", cfg)
		if err != nil {
			return res, err
		}
		res.Already = res.Already && already
		res.Details = append(res.Details, "iptables: "+out)
		res.Command = "iptables -t nat -A PREROUTING -p udp --dport " + cfg.IPTRange() + " -j DNAT --to-destination :" + strconv.Itoa(cfg.Port)
		if which("ip6tables") {
			already6, out6, err6 := iptablesApply(ctx, "ip6tables", cfg)
			if err6 != nil {
				res.Details = append(res.Details, "ip6tables failed: "+out6)
				res.IPv6 = "failed: " + out6
			} else {
				res.Already = res.Already && already6
				res.Details = append(res.Details, "ip6tables: "+out6)
				res.IPv6 = "applied"
			}
		} else {
			res.IPv6 = "ip6tables absent, IPv4 only"
		}
	} else if which("nft") {
		backend = "nftables"
		already, out, err := nftApply(ctx, "ip", cfg)
		if err != nil {
			return res, err
		}
		res.Already = res.Already && already
		res.Details = append(res.Details, "nft ip: "+out)
		res.Command = "nft add rule ip nat prerouting udp dport " + cfg.RangeString() + " dnat to :" + strconv.Itoa(cfg.Port)
		already6, out6, err6 := nftApply(ctx, "ip6", cfg)
		if err6 != nil {
			res.Details = append(res.Details, "nft ip6 failed: "+out6)
			res.IPv6 = "failed: " + out6
		} else {
			res.Already = res.Already && already6
			res.Details = append(res.Details, "nft ip6: "+out6)
			res.IPv6 = "applied"
		}
	} else {
		return nil, fmt.Errorf("no firewall backend found: neither iptables nor nft is installed")
	}
	res.Backend = backend
	res.Applied = true
	ufw, ufwDetails := ufwAllow(ctx, cfg)
	res.UFW = ufw
	res.Details = append(res.Details, ufwDetails...)
	persisted, persistCmd := persist(ctx)
	res.Persisted = persisted
	res.PersistCmd = persistCmd
	res.Output = strings.Join(res.Details, "\n")
	writeHopState(cfg)
	logger.Info("v17 hop apply: port ", cfg.Port, " range ", cfg.RangeString(), " backend=", backend, " already=", res.Already)
	return res, nil
}

// HopRemove removes DNAT + UFW for cfg and deletes its state file.
func HopRemove(cfg HopConfig) (*HopResult, error) {
	cfg = normalizeHopConfig(cfg)
	if err := ValidateHopConfig(cfg); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res := &HopResult{Port: cfg.Port, Start: cfg.Start, End: cfg.End, Interval: cfg.IntervalSec, Already: true}
	if which("iptables") {
		res.Backend = "iptables"
		already, out, err := iptablesRemove(ctx, "iptables", cfg)
		if err != nil {
			return res, err
		}
		res.Already = res.Already && already
		res.Details = append(res.Details, "iptables: "+out)
		if which("ip6tables") {
			already6, out6, err6 := iptablesRemove(ctx, "ip6tables", cfg)
			if err6 == nil {
				res.Already = res.Already && already6
				res.Details = append(res.Details, "ip6tables: "+out6)
			}
		}
	} else if which("nft") {
		res.Backend = "nftables"
		already, out, err := nftRemove(ctx, "ip", cfg)
		if err != nil {
			return res, err
		}
		res.Already = res.Already && already
		res.Details = append(res.Details, "nft ip: "+out)
		already6, out6, err6 := nftRemove(ctx, "ip6", cfg)
		if err6 == nil {
			res.Already = res.Already && already6
			res.Details = append(res.Details, "nft ip6: "+out6)
		}
	} else {
		return nil, fmt.Errorf("no firewall backend found")
	}
	res.Details = append(res.Details, ufwDelete(ctx, cfg)...)
	persisted, persistCmd := persist(ctx)
	res.Persisted = persisted
	res.PersistCmd = persistCmd
	res.Applied = false
	res.Output = strings.Join(res.Details, "\n")
	removeHopState(cfg.Port)
	logger.Info("v17 hop remove: port ", cfg.Port, " range ", cfg.RangeString())
	return res, nil
}

// HopUpdate removes oldCfg then applies newCfg (idempotent on the new side).
func HopUpdate(oldCfg, newCfg HopConfig) (*HopResult, error) {
	if oldCfg.RangeString() == newCfg.RangeString() && oldCfg.Port == newCfg.Port {
		return HopApply(newCfg)
	}
	if _, err := HopRemove(oldCfg); err != nil {
		return nil, fmt.Errorf("hop update: failed to remove old %s -> %d: %v", oldCfg.RangeString(), oldCfg.Port, err)
	}
	return HopApply(newCfg)
}
