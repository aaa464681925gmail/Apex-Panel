package service

// v17 scanner extension (video https://youtu.be/oAMvEMaSa4g at 04:08):
// REALITY Target Scanner, panel title "REALITY 目标扫描器".
//
// What this is, honestly:
//   - Blank input = scan the v17 approved candidate pool only (19 domains,
//     non-CF, no cloudflare.com even though the video chose it, no
//     microsoft/download.microsoft.com due to the >8192-byte Reality
//     cert-record risk, no section-4 exclusions from
//     reality_disguise_domains.txt, no upstream 52-domain list).
//   - A single domain input = one TLS validation of that domain (cert,
//     TLS version, ALPN, latency). The row is flagged approved=false
//     when the domain is outside the approved pool; Use is still
//     allowed, but the flag is shown, not hidden.
//   - IP / CIDR range scanning is NOT implemented here: Go's stdlib
//     TLS dial gives no Reality-usable SNI cert for a bare IP, and
//     sweeping a CIDR from the panel server would be a mass scan, not
//     a target lookup. The API returns a clear not-implemented error
//     for IP/CIDR input instead of fake rows. Do not claim range
//     scanning works.
//   - Key exchange: Go 1.27's crypto/tls ConnectionState DOES expose
//     it (CurveID, stringer name e.g. X25519MLKEM768, exactly the
//     value his panel shows), so the detail popup reports the real
//     negotiated group. (An older note claimed the stdlib did not
//     expose it; that was true for older Go, not for Go 1.27.)
//   - Detail popup fields (his panel's layout, same Chinese labels):
//     可用, 使用的SNI, TLS, ALPN, 密钥交换, 证书, 证书有效期至,
//     证书链, 延迟. Every value comes from the live TLS dial:
//     SNI = the ServerName dialed, TLS = negotiated version, ALPN =
//     negotiated protocol, cert = leaf CN/DNS + issuer organisation,
//     expiry = leaf NotAfter (panel-server local time), chain = sum
//     of the presented certificates' DER bytes, latency = dial +
//     handshake time. Nothing is invented; if a value is absent
//     (e.g. no peer cert on a failed dial) the field shows "—".
//   - This scan runs from the panel server (overseas). It CANNOT prove
//     China-side DNS safety: a domain can pass here and still resolve
//     domestically in China (the bilibili lesson). The UI carries that
//     warning, and China-side verification stays a phone/itdog step.
//   - Scanner never auto-changes an existing inbound. Only the per-row
//     Use button calls the existing setRealityDomain, which sets
//     Target + SNI together atomically in the open form.

import (
	"crypto/tls"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"
)

// RealityApprovedCandidates is used ONLY for the approved flag on a
// manually scanned domain (in-pool or not). It is NOT scanned as a
// pool and is NOT a candidate-list search: blank input is an error.
// 2026-10-28 user order: preset = ONLY user-requested domains.
// The 7 extra approved-only domains (apple, bing, amazon, tesla,
// itunes.apple.com, netflix, tiktok) were removed 2026-10-28 14:19,
// so this list is exactly the frontend cycle list
// (realityCycleDomains in web/html/modals/inbound_modal.html).
var RealityApprovedCandidates = []string{
	"www.cam.ac.uk", "www.ed.ac.uk", "www.utoronto.ca",
	"www.harvard.edu", "www.usc.edu", "www.georgetown.edu",
	"www.hmc.edu", "www.titech.ac.jp",
	"www.cisco.com", "www.nokia.com", "www.hoyoverse.com",
	"www.lovelive-anime.jp", "www.revolve.com", "www.samsung.com",
	"www.oracle.com", "www.intel.com", "www.adobe.com",
	"www.dell.com", "store.steampowered.com", "www.nvidia.com",
	"www.lenovo.com", "www.hp.com", "www.ibm.com",
	"www.ea.com", "www.blizzard.com",
	"www.canon.com", "www.asus.com", "www.nikon.com",
	"www.toyota.com", "www.lg.com",
}

func realityApproved(domain string) bool {
	for _, d := range RealityApprovedCandidates {
		if d == domain {
			return true
		}
	}
	return false
}

var realityDomainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

func normalizeRealityTarget(raw string) (string, error) {
	q := strings.TrimSpace(strings.ToLower(raw))
	q = strings.TrimPrefix(q, "https://")
	q = strings.TrimPrefix(q, "http://")
	// v21: strip path AND any :port, not only :443. The old code kept
	// e.g. "www.nokia.com:8443" intact, which then failed the domain
	// regex and surfaced as a confusing error; Target fields routinely
	// carry ":443" or other ports.
	if i := strings.Index(q, "/"); i >= 0 {
		q = q[:i]
	}
	if i := strings.LastIndex(q, ":"); i >= 0 {
		rest := q[i+1:]
		isPort := len(rest) > 0
		for _, ch := range rest {
			if ch < '0' || ch > '9' {
				isPort = false
			}
		}
		if isPort {
			q = q[:i]
		}
	}
	q = strings.TrimSpace(q)
	// Scan-only, manual domain only (user 2026-10-27 06:00): no
	// blank pool scan, no candidate-list search, no find-target.
	// Empty input is an error, not a pool scan.
	if q == "" {
		return "", fmt.Errorf("请手动输入要检测的域名（如 www.samsung.com），只做单域名检测")
	}
	if strings.Contains(q, "/") {
		return "", fmt.Errorf("IP/CIDR 范围扫描未实现：请手动输入单个域名验证")
	}
	if net.ParseIP(q) != nil {
		return "", fmt.Errorf("IP 直扫未实现：裸 IP 没有可用的 Reality SNI 证书，请手动输入单个域名验证")
	}
	if !realityDomainRe.MatchString(q) || len(q) > 253 {
		return "", fmt.Errorf("输入无效：请填单个域名（如 www.samsung.com）；IP/CIDR 范围扫描未实现")
	}
	return q, nil
}

type RealityScanRow struct {
	Domain      string `json:"domain"`
	Target      string `json:"target"`
	Status      string `json:"status"`
	TLS         string `json:"tls"`
	ALPN        string `json:"alpn"`
	KeyExchange string `json:"keyExchange"`
	Certificate string `json:"certificate"`
	CertChain   string `json:"certChain"`
	LatencyMs   int64  `json:"latencyMs"`
	Approved    bool   `json:"approved"`
	// Detail-popup fields (his panel's layout). SNI is the ServerName
	// actually dialed; CertExpiry is the leaf NotAfter formatted as
	// "2006-01-02 15:04" in the panel server's local time; CertChainBytes
	// is the same total as CertChain, as a number.
	SNI            string `json:"sni"`
	CertExpiry     string `json:"certExpiry"`
	CertChainBytes int    `json:"certChainBytes"`
	// Reason: why the domain does NOT meet Reality target standards,
	// shown below the popup card when Status is 不可用 (and, for the
	// CF case only, ALSO inside the card per user 2026-10-27 07:13:
	// 加在绿色框里面). Empty when 可用.
	Reason string `json:"reason"`
	// IsCloudflare: evidence-based CF CDN detection (issuer and/or
	// resolved IP in Cloudflare AS13335 ranges). When true the card
	// shows the CF warning inside the green card itself.
	IsCloudflare bool `json:"isCloudflare"`
}

type RealityScanResult struct {
	Rows []RealityScanRow `json:"rows"`
	Note string           `json:"note"`
}

// His panel's detail popup shows the bare version ("1.3"), not
// "TLS 1.3": the row label already says TLS, so the value is bare.
func tlsVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "1.3"
	case tls.VersionTLS12:
		return "1.2"
	case tls.VersionTLS11:
		return "1.1"
	case tls.VersionTLS10:
		return "1.0"
	default:
		return fmt.Sprintf("0x%04x", v)
	}
}

// certMatchesDomain: leaf cert covers the SNI domain, STRICT.
// Exact match, or a single-level wildcard: "*.parent" matches only a
// domain that is exactly one label + "." + parent (e.g.
// "*.lovelive-anime.jp" matches "a.lovelive-anime.jp", but NOT
// "lovelive-anime.jp", and NOT a deeper subdomain). CN and every DNS
// SAN are checked, but a wildcard never matches across levels:
// "*.live.x.com" does NOT match "x.com" (live is an extra label, and
// "x.com" does not even end in ".live.x.com"), and does NOT match
// "a.b.live.x.com". This is the rule behind the 2026-10-27 07:11
// screenshot: scanned x.com, cert *.live.x.com => mismatch, 不可用.
func certMatchesDomain(domain, cn string, dnsNames []string) bool {
	domain = strings.ToLower(strings.TrimSpace(domain))
	names := append(append([]string{}, dnsNames...), cn)
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		if n == domain {
			return true
		}
		if strings.HasPrefix(n, "*.") {
			parent := n[2:]
			if parent == "" {
				continue
			}
			if !strings.HasSuffix(domain, "."+parent) {
				continue
			}
			// Exactly one label in front of parent: no dot in prefix.
			prefix := domain[:len(domain)-len(parent)-1]
			if prefix != "" && !strings.Contains(prefix, ".") {
				return true
			}
		}
	}
	return false
}

// Cloudflare AS13335 published IP ranges (evidence-based CF
// detection, NOT a hardcoded domain list: any domain resolving into
// these ranges is CF-fronted, whichever domain it is). Source:
// Cloudflare's published IP ranges; if Cloudflare adds ranges in the
// future this list needs a refresh, but issuer detection below still
// catches CF-managed certs independently.
var cloudflareCIDRs = []string{
	"103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"104.16.0.0/13", "104.24.0.0/14", "108.162.192.0/18",
	"131.0.72.0/22", "141.101.64.0/18", "162.158.0.0/15",
	"172.64.0.0/13", "173.245.48.0/20", "188.114.96.0/20",
	"190.93.240.0/20", "197.234.240.0/22", "198.41.128.0/17",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32",
	"2405:b500::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

func ipIsCloudflare(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, c := range cloudflareCIDRs {
		if _, n, err := net.ParseCIDR(c); err == nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

// certIsCloudflare: leaf cert issued by / for Cloudflare. Either
// signal alone is strong evidence; IP-range detection (below) is the
// second, independent signal. A CF edge cert is typically issued by
// "Cloudflare Inc" (or a SAN on a cloudflare domain); non-CF sites
// issued by e.g. DigiCert/Google Trust for their own domain do not
// match, so this does not flag ordinary sites.
func certIsCloudflare(leafIssuerOrg, leafIssuerCN string, dnsNames []string) bool {
	for _, s := range append(append([]string{}, dnsNames...), leafIssuerOrg, leafIssuerCN) {
		if strings.Contains(strings.ToLower(s), "cloudflare") {
			return true
		}
	}
	return false
}

// probeRealityTarget: 可用 means the domain MEETS Reality target
// usage standards (user 2026-10-27 06:00), not merely that TCP/TLS
// connected. All of these must hold, checked on the live dial:
//  1. TCP + TLS handshake to :443 succeeds
//  2. TLS version is 1.3 (Reality is a TLS 1.3 disguise; a 1.2-only
//     site cannot serve as a Reality target)
//  3. ALPN negotiated (h2 or http/1.1 offered, server picked one)
//  4. Key exchange group negotiated (CurveID present, e.g.
//     X25519MLKEM768 / X25519)
//  5. Leaf cert present, chain bytes > 0, leaf not expired
//  6. Leaf cert matches the SNI domain (exact or wildcard)
//
// Any failure => 不可用, with Reason naming the failed criteria.
// The 8 popup rows are still filled with the measured values, so the
// user can see exactly which standard failed.
func probeRealityTarget(domain string) RealityScanRow {
	row := RealityScanRow{
		Domain: domain, Target: domain + ":443",
		Approved: realityApproved(domain),
		SNI:      domain,
		// Go 1.27: ConnectionState.CurveID is the real negotiated
		// group (e.g. X25519MLKEM768); filled after the handshake.
		KeyExchange: "—",
		CertExpiry:  "—",
		Certificate: "—",
		CertChain:   "—",
	}
	// CF signal 1 (independent of cert): resolved IPs. Lookup is
	// best-effort only: if DNS fails here, the dial below still runs
	// and issuer detection still applies, so a lookup failure never
	// turns a scan into a false 不可用.
	ipIsCF := false
	if ips, lerr := net.LookupIP(domain); lerr == nil {
		for _, ip := range ips {
			if ipIsCloudflare(ip) {
				ipIsCF = true
				break
			}
		}
	}
	start := time.Now()
	dialer := &net.Dialer{Timeout: 8 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", domain+":443", &tls.Config{
		ServerName:         domain,
		InsecureSkipVerify: true,
		NextProtos:         []string{"h2", "http/1.1"},
	})
	row.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		row.Status = "不可用"
		row.Reason = "无法连接/握手失败：" + err.Error()
		return row
	}
	defer conn.Close()
	st := conn.ConnectionState()
	row.TLS = tlsVersionName(st.Version)
	row.ALPN = st.NegotiatedProtocol
	if row.ALPN == "" {
		row.ALPN = "—"
	}
	if st.CurveID != 0 {
		row.KeyExchange = st.CurveID.String()
	}
	var fails []string
	if st.Version != tls.VersionTLS13 {
		fails = append(fails, "TLS 不是 1.3（实测 "+row.TLS+"）")
	}
	if st.NegotiatedProtocol == "" {
		fails = append(fails, "未协商出 ALPN")
	}
	if st.CurveID == 0 {
		fails = append(fails, "未协商出密钥交换组")
	}
	if len(st.PeerCertificates) == 0 {
		fails = append(fails, "无证书")
	} else {
		leaf := st.PeerCertificates[0]
		name := leaf.Subject.CommonName
		if len(leaf.DNSNames) > 0 {
			name = leaf.DNSNames[0]
		}
		issuer := leaf.Issuer.CommonName
		if len(leaf.Issuer.Organization) > 0 {
			issuer = leaf.Issuer.Organization[0]
		}
		// His panel's format, half-width parens exactly:
		// www.cloudflare.com (Google Trust Services)
		row.Certificate = fmt.Sprintf("%s (%s)", name, issuer)
		row.CertExpiry = leaf.NotAfter.Format("2006-01-02 15:04")
		total := 0
		for _, c := range st.PeerCertificates {
			total += len(c.Raw)
		}
		row.CertChainBytes = total
		row.CertChain = fmt.Sprintf("%d B", total)
		if total == 0 {
			fails = append(fails, "证书链为空")
		}
		if time.Now().After(leaf.NotAfter) {
			fails = append(fails, "证书已过期（有效期至 "+row.CertExpiry+"）")
		}
		if !certMatchesDomain(domain, leaf.Subject.CommonName, leaf.DNSNames) {
			fails = append(fails, "证书与检测域名不匹配")
		}
		// CF signal 2 (independent of IP): cert issuer / SANs.
		// Either signal => CF CDN, and CF is a hard 不可用 for a
		// Reality disguise domain (user standing rule: non-CF only;
		// user 2026-10-27 07:13: 应该提示不合格，提示套了cf cdn).
		// The verbatim phrase "套了 Cloudflare CDN" is in the reason
		// so the frontend can also surface it inside the card.
		issuerOrg := ""
		if len(leaf.Issuer.Organization) > 0 {
			issuerOrg = leaf.Issuer.Organization[0]
		}
		if ipIsCF || certIsCloudflare(issuerOrg, leaf.Issuer.CommonName, leaf.DNSNames) {
			row.IsCloudflare = true
			fails = append([]string{"套了 Cloudflare CDN，不合格"}, fails...)
		}
	}
	if len(fails) == 0 {
		row.Status = "可用"
	} else {
		row.Status = "不可用"
		row.Reason = "不符合 Reality 使用标准：" + strings.Join(fails, "、")
	}
	return row
}

// ScanRealityTargets: single manually-entered domain only, one row.
// Blank / pool / candidate-list scanning was removed per user
// 2026-10-27 06:00 (only scan, no find-target).
func ScanRealityTargets(rawQuery string) (*RealityScanResult, error) {
	domain, err := normalizeRealityTarget(rawQuery)
	if err != nil {
		return nil, err
	}
	return &RealityScanResult{
		Rows: []RealityScanRow{probeRealityTarget(domain)},
		Note: "单域名检测：手动输入域名，实测其 TLS 是否符合 Reality 目标使用标准；面板服务器在境外扫描，不证明国内侧解析安全，国内侧请用手机/itdog 再验。",
	}, nil
}
