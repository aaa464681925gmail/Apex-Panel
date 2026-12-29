#!/usr/bin/env python3
"""client-guard: real per-client speed limiting + daily-quota throttle for x-ui.

The Apex panel's speedLimit field is decorative (it only fills Xray policy
one-way-idle timeout fields; measured 2026-11-03: no effect on throughput).
This daemon implements the real thing:

- A client with panel speedLimit > 0 is capped at that value (MB/s) all day.
- A client without speedLimit gets a daily full-speed allowance
  (default 20 GiB/day); once the day's up+down total passes it, the client
  is capped at the quota tier (default 1 MB/s) until local midnight.
- Caps are enforced by routing the client (Xray routing rule on
  inboundTag+user, added live through the Xray API) to a per-tier SOCKS
  outbound that crosses a loopback relay (one aux Xray), with an HTB class
  on `lo` keyed by the relay's 127.0.0.x address shaping both directions.
- Everything is reconciled from live state (lsrules/lso) every poll, so
  Xray restarts (e.g. by the disable-watchdog) self-heal within one cycle.

Config: /etc/client-guard/config.json
  {"defaultDailyGB": 20, "quotaTierMBs": 1,
   "overrides": {"<inbound_id>|<email>": {"dailyGB": 50, "tierMBs": 2}}}
State:  /var/lib/client-guard/state.json   Log: /var/log/client-guard.log
"""
import hashlib, ipaddress, json, os, re, socket, sqlite3, subprocess, sys, time

DB = "/etc/x-ui/x-ui.db"
CFG = "/etc/client-guard/config.json"
STATE = "/var/lib/client-guard/state.json"
LOGF = "/var/log/client-guard.log"
AUXJSON = "/opt/client-guard/aux.json"
XRAY = "/usr/local/x-ui/bin/xray-linux-amd64"
APISRV = "127.0.0.1:62789"
POLL = 10
GIB = 1024 ** 3
ACCESS_LOG = "/usr/local/x-ui/access.log"
# Bulk-connection kill (2026-12-12, relaxed 2026-12-16): routing rules /
# RemoveUser only affect NEW connections; already-established bulk
# transfers keep full speed and blow through the quota (RN client 11:
# throttled at 12:55, still ran to 97.7 GiB). On throttle/disable
# transitions, kill the client's existing bulk outbound sockets so
# reconnects land on the throttled outbound (or get refused).
# Attribution: a socket must (a) belong to the xray process, outbound,
# (b) have moved >= KILL_MIN_BYTES on this single connection, (c) be
# actively transferring, and (d) peer with an IP the client itself
# connected to recently (per access.log).
# 2026-12-16 (RN inbound100 client12, cap 128 KB/s): the old 200 MiB
# single-connection threshold + 6-round watch could not hold a client
# rotating across many parallel connections -- each socket stayed under
# 200 MiB, watch rounds ran out in ~1 minute, and traffic kept growing
# 62-134 MiB/cycle at full speed. Threshold is now 1 MiB, the watch runs
# until growth actually falls to near the cap, and any capped client
# still growing far above its cap re-arms the kill every cycle (not only
# on the throttle transition). Over quota means throttled, period.
KILL_MIN_BYTES = 1 * 1024 * 1024
KILL_ACTIVE_MS = 30000
KILL_MAX = 64
KILL_WATCH_SECONDS = 1800
KILL_WATCH_ROUNDS = 180


def log(msg):
    line = time.strftime("%Y-%m-%d %H:%M:%S") + " " + msg
    try:
        with open(LOGF, "a") as f:
            f.write(line + "\n")
    except OSError:
        pass
    print(line, flush=True)


def load_json(path, default):
    try:
        return json.load(open(path))
    except Exception:
        return default


def save_json(path, obj):
    tmp = path + ".tmp"
    with open(tmp, "w") as f:
        json.dump(obj, f)
    os.replace(tmp, path)


def resolve_api():
    # The panel's Xray API port comes from the generated config's "api"
    # inbound; fall back to the fleet-standard 62789.
    global APISRV
    try:
        c = json.load(open("/usr/local/x-ui/bin/config.json"))
        for ib in c.get("inbounds", []):
            if ib.get("tag") == "api" and ib.get("port"):
                APISRV = "127.0.0.1:%d" % ib["port"]
                return
    except Exception:
        pass


READ_ONLY = ("lsrules", "lso", "inbounduser")
TRANSIENT = ("deadlineexceeded", "unavailable", "failed to dial",
             "error reading from server")


def api(*args):
    # --server must precede positional args or xray's flag parser ignores it
    cmd = [XRAY, "api", args[0], "--server=" + APISRV] + list(args[1:])
    r = None
    for attempt in range(3):
        try:
            r = subprocess.run(cmd, capture_output=True, text=True, timeout=30)
        except subprocess.TimeoutExpired:
            # Read-only calls are safe to retry; mutating calls are left to
            # the next 10s cycle (the server may already have applied them,
            # and a retry could double-apply a rule/outbound/user).
            if args[0] in READ_ONLY and attempt < 2:
                time.sleep(2)
                continue
            raise RuntimeError("api %s timed out" % args[0])
        out = ((r.stderr or "") + (r.stdout or "")).lower()
        if r.returncode == 0:
            return r
        if "connection" in out:
            resolve_api()
            cmd = [XRAY, "api", args[0], "--server=" + APISRV] + list(args[1:])
        if args[0] in READ_ONLY and attempt < 2 and any(t in out for t in TRANSIENT):
            time.sleep(2)
            continue
        return r
    return r


def live_email(email, inbound_id):
    # 方案3（2026-12-04）：面板给 xray 的邮箱按（入站 id）加后缀
    # （email#inbound_id，如 "5#2"），xray 统计天然按（入站，邮箱）
    # 分开，面板库里仍存原邮箱。guard 与 xray 打交道（add/remove
    # user、routing rule、config 查找）一律用带后缀的 live 邮箱；
    # DB 读写（client_traffics、inbounds settings）仍用原邮箱。
    # 注意：不要再改回原邮箱——2026-12-04 之前 xray 用原邮箱才返回
    # 原样（当时 93k 条 "no config entry" 就是旧假设错的证据）；
    # 后缀化之后 xray 里只有带后缀的用户，原邮箱查不到任何东西。
    return "%s#%s" % (email, inbound_id)


def api_rules():
    r = api("lsrules")
    if r.returncode != 0:
        raise RuntimeError("lsrules failed: " + (r.stderr or r.stdout)[:200])
    d = json.loads(r.stdout)
    out = {}
    for rule in d.get("rules", []):
        # lsrules' compact form: {"ruleTag": <tag>, "tag": <outboundTag>}
        tag = rule.get("ruleTag")
        if tag:
            out[tag] = rule.get("outboundTag") or rule.get("tag")
    return out


def api_outbounds():
    r = api("lso")
    if r.returncode != 0:
        raise RuntimeError("lso failed: " + (r.stderr or r.stdout)[:200])
    d = json.loads(r.stdout)
    return {o.get("tag") for o in d.get("outbounds", []) if o.get("tag")}


def api_add_outbound(tag, ip):
    body = {"outbounds": [{"tag": tag, "protocol": "socks",
                           "settings": {"servers": [{"address": ip, "port": 18080}]}}]}
    p = "/tmp/cg-out-%s.json" % tag
    save_json(p, body)
    r = api("ado", p)
    if r.returncode != 0:
        raise RuntimeError("ado %s failed: %s" % (tag, (r.stderr or r.stdout)[:200]))


def api_add_rule(tag, inbound_tag, email, outbound_tag):
    body = {"routing": {"rules": [{"type": "field", "ruleTag": tag,
                                   "inboundTag": [inbound_tag], "user": [email],
                                   "outboundTag": outbound_tag}]}}
    p = "/tmp/cg-rule-%s.json" % tag
    save_json(p, body)
    r = api("adrules", "-append", p)
    if r.returncode != 0:
        raise RuntimeError("adrules %s failed: %s" % (tag, (r.stderr or r.stdout)[:200]))


# Guard-maintained tail rules (moved out of the panel template 2026-11-25):
# appended after every cg-* throttle rule, in this exact relative order, so a
# throttled client hits its throttle rule before google-v6 / ip-block rules,
# while google still precedes the geoip:cn block (gstatic resolves to
# geoip:cn-classified IPs and must not be blocked).
def tail_rules(block_cn=True):
    # blockCN=false in config.json lifts the mainland site/IP block
    # (user order per host, e.g. LowEnd 2026-12-18); private/BT stay.
    rules = [("guard-google-v6", {"type": "field",
                                  "domain": ["geosite:google", "domain:gstatic.com"],
                                  "outboundTag": "direct-v6"})]
    if block_cn:
        rules += [("guard-block-cn", {"type": "field", "domain": ["geosite:cn"],
                                      "outboundTag": "blocked"}),
                  ("guard-block-cnip", {"type": "field", "ip": ["geoip:cn"],
                                        "outboundTag": "blocked"})]
    rules += [("guard-block-priv", {"type": "field", "ip": ["geoip:private"],
                                    "outboundTag": "blocked"}),
              ("guard-block-bt", {"type": "field", "protocol": ["bittorrent"],
                                  "outboundTag": "blocked"})]
    return rules


def api_add_tail_rule(tag, rule):
    r2 = dict(rule)
    r2["ruleTag"] = tag
    p = "/tmp/cg-rule-%s.json" % tag
    save_json(p, {"routing": {"rules": [r2]}})
    r = api("adrules", "-append", p)
    if r.returncode != 0:
        raise RuntimeError("adrules %s failed: %s" % (tag, (r.stderr or r.stdout)[:200]))


def api_remove_rule(tag):
    r = api("rmrules", tag)
    if r.returncode != 0:
        raise RuntimeError("rmrules %s failed: %s" % (tag, (r.stderr or r.stdout)[:200]))


def api_remove_user(inbound_tag, email):
    r = api("rmu", "-tag=" + inbound_tag, email)
    out = (r.stdout or "") + (r.stderr or "")
    if r.returncode != 0 and "not found" not in out:
        raise RuntimeError("rmu %s/%s failed: %s" % (inbound_tag, email, out[:200]))


def api_user_present(inbound_tag, email):
    r = api("inbounduser", "-tag=" + inbound_tag)
    if r.returncode != 0:
        return False
    try:
        d = json.loads(r.stdout)
        return any(u.get("email") == email for u in d.get("users", []))
    except Exception:
        return False


def api_add_user(inbound_tag, email):
    # adu only accepts a complete, buildable inbound detour: copy the whole
    # inbound from the generated config and narrow its clients to this user.
    detour = None
    try:
        c = json.load(open("/usr/local/x-ui/bin/config.json"))
        for ib in c.get("inbounds", []):
            if ib.get("tag") == inbound_tag:
                for cl in (ib.get("settings") or {}).get("clients") or []:
                    if cl.get("email") == email:
                        ib["settings"]["clients"] = [cl]
                        detour = ib
                        break
    except Exception:
        detour = None
    if detour is None:
        raise RuntimeError("no config entry for %s/%s" % (inbound_tag, email))
    p = "/tmp/cg-adu-%s.json" % inbound_tag
    save_json(p, {"inbounds": [detour]})
    r = api("adu", p)
    out = (r.stdout or "") + (r.stderr or "")
    if r.returncode != 0 or "Added 1 user" not in out or not api_user_present(inbound_tag, email):
        raise RuntimeError("adu %s/%s failed: %s" % (inbound_tag, email, out[:200]))


def set_traffic_enable(inbound_id, email, enable):
    con = sqlite3.connect(DB, timeout=5)
    con.execute("PRAGMA busy_timeout=5000")
    try:
        con.execute("UPDATE client_traffics SET enable=? WHERE inbound_id=? AND email=?",
                    (1 if enable else 0, inbound_id, email))
        con.commit()
    finally:
        con.close()


def config_client_entry(inbound_tag, email):
    """The protocol-complete client object from the generated xray config."""
    try:
        c = json.load(open("/usr/local/x-ui/bin/config.json"))
        for ib in c.get("inbounds", []):
            if ib.get("tag") == inbound_tag:
                for cl in (ib.get("settings") or {}).get("clients") or []:
                    if cl.get("email") == email:
                        return cl
    except Exception:
        pass
    return None



_ACC_RE = re.compile(
    r"^(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2})\.\d+ .* accepted "
    r"(?:tcp|udp):(\[[^\]]+\]|[^:\s]+):(\d+) \[.*\] email: (\S+)\s*$")


def _client_dest_ips(live_em, minutes=120):
    """IPs this client connected to recently, from the xray access log.

    Domains are resolved locally; on a CDN the answer set may not contain
    the exact peer IP xray used, in which case the kill round simply
    finds nothing (safe failure: no other client is touched)."""
    hosts = set()
    cutoff = time.time() - minutes * 60
    try:
        size = os.path.getsize(ACCESS_LOG)
        with open(ACCESS_LOG, "rb") as f:
            # access.log rotates by truncation; only the tail can be recent
            f.seek(max(0, size - 16 * 1024 * 1024))
            data = f.read().decode("utf-8", "ignore")
    except OSError:
        return set()
    for line in data.splitlines():
        m = _ACC_RE.match(line)
        if not m or m.group(4) != live_em:
            continue
        try:
            ts = time.mktime(time.strptime(m.group(1), "%Y/%m/%d %H:%M:%S"))
        except Exception:
            continue
        if ts >= cutoff:
            hosts.add(m.group(2).strip("[]"))
    ips = set()
    for h in hosts:
        try:
            ipaddress.ip_address(h)
            ips.add(h)
            continue
        except ValueError:
            pass
        try:
            for info in socket.getaddrinfo(h, None, proto=socket.IPPROTO_TCP):
                ips.add(info[4][0])
        except Exception:
            continue
    return ips


def _ss_addr(host):
    # ss filter syntax needs [brackets] around IPv6 literals
    return "[%s]" % host if ":" in host else host


def _split_addrport(s):
    if s.startswith("["):
        host, _, port = s[1:].partition("]:")
        return host, int(port)
    host, _, port = s.rpartition(":")
    return host, int(port)


def force_reconnect(key, live_em):
    # No access.log: cannot attribute bulk sockets. rmu+adu drops existing
    # (pre-throttle/mux) connections; reconnects hit the throttle rule.
    # Guard against config.json/DB divergence: if adu cannot rebuild the
    # user (no config entry), do NOT rmu -- that would kick the client
    # offline until reconcile. Skip instead.
    try:
        iid = int(str(key).split("|", 1)[0])
    except Exception:
        return 0
    con = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=3)
    con.execute("PRAGMA busy_timeout=5000")
    try:
        row = con.execute("SELECT port FROM inbounds WHERE id=?", (iid,)).fetchone()
    finally:
        con.close()
    if not row:
        return 0
    itag = inbound_tags().get(row[0], "inbound-%s" % row[0])
    if config_client_entry(itag, live_em) is None:
        log("force-reconnect %s skipped: no config entry for %s/%s, "
            "rmu would strand client" % (key, itag, live_em))
        return 0
    api_remove_user(itag, live_em)
    time.sleep(1)
    api_add_user(itag, live_em)
    log("force-reconnect %s on %s (rmu+adu, no access.log)" % (key, itag))
    return 1

def kill_bulk_conns(key, live_em, reason, inbound_ports):
    """Kill this client's established bulk outbound sockets. Returns count."""
    try:
        dest_ips = _client_dest_ips(live_em)
        if not dest_ips:
            return force_reconnect(key, live_em)
        r = subprocess.run(["ss", "-tinp", "state", "established"],
                           capture_output=True, text=True, timeout=15)
        lines = r.stdout.splitlines()
        cands = []
        for i, line in enumerate(lines):
            if "xray" not in line or "users:((" not in line:
                continue
            parts = line.split()
            if len(parts) < 5:
                continue
            try:
                lhost, lport = _split_addrport(parts[2])
                phost, pport = _split_addrport(parts[3])
            except Exception:
                continue
            if lport in inbound_ports:
                continue  # inbound side, not an outbound bulk transfer
            try:
                lip = ipaddress.ip_address(lhost)
                pip = ipaddress.ip_address(phost)
            except ValueError:
                continue
            if lip.is_loopback or pip.is_loopback or pip.is_private \
                    or pip.is_link_local:
                continue  # relay / internal traffic, already shaped
            if phost not in dest_ips:
                continue  # not a destination of this client: hands off
            info = lines[i + 1] if i + 1 < len(lines) else ""
            mb = re.search(r"bytes_received:(\d+)", info)
            ms = re.search(r"bytes_sent:(\d+)", info)
            moved = (int(mb.group(1)) if mb else 0) + \
                    (int(ms.group(1)) if ms else 0)
            if moved < KILL_MIN_BYTES:
                continue
            mr = re.search(r"lastrcv:(\d+)", info)
            mt = re.search(r"lastsnd:(\d+)", info)
            idle = min(int(mr.group(1)) if mr else 10 ** 9,
                       int(mt.group(1)) if mt else 10 ** 9)
            if idle > KILL_ACTIVE_MS:
                continue  # big but idle: not what is blowing the quota
            cands.append((moved, lhost, lport, phost, pport))
        # largest first: drain the pre-throttle pool fastest, and if the
        # cap on kills per round ever binds, the small fry wait a cycle
        cands.sort(reverse=True)
        killed = 0
        for moved, lhost, lport, phost, pport in cands[:KILL_MAX]:
            kr = subprocess.run(
                ["ss", "-K", "src", _ss_addr(lhost), "sport", "=", str(lport),
                 "dst", _ss_addr(phost), "dport", "=", str(pport)],
                capture_output=True, text=True, timeout=10)
            if kr.returncode == 0:
                killed += 1
                log("kill-bulk %s (%s): killed %s:%d -> %s:%d (%.0f MiB moved)"
                    % (key, reason, lhost, lport, phost, pport,
                       moved / 1048576))
            else:
                log("kill-bulk %s (%s): ss -K failed for %s:%d -> %s:%d (%s)"
                    % (key, reason, lhost, lport, phost, pport,
                       (kr.stderr or kr.stdout).strip()[:120]))
        if not killed:
            log("kill-bulk %s (%s): no bulk sockets matched" % (key, reason))
        return killed
    except Exception as e:
        log("kill-bulk %s (%s) error: %r" % (key, reason, e))
        return 0


def run(cmd):
    return subprocess.run(cmd, capture_output=True, text=True, timeout=15)


def ensure_tc(tiers):
    """tiers: {tierKBs: {"ip":..., "classid": int, "prio": int}}"""
    run(["tc", "qdisc", "replace", "dev", "lo", "root", "handle", "1:", "htb", "default", "999"])
    run(["tc", "class", "replace", "dev", "lo", "parent", "1:", "classid", "1:999",
         "htb", "rate", "10000mbit"])
    for kbs, t in tiers.items():
        kbit = max(8, round(kbs * 8))
        run(["tc", "class", "replace", "dev", "lo", "parent", "1:",
             "classid", "1:%d" % t["classid"], "htb", "rate", "%dkbit" % kbit, "ceil", "%dkbit" % kbit, "burst", "256kb", "cburst", "256kb"])
        # tc filter replace without a handle accumulates duplicates every
        # cycle (2220 filters seen on RN, src filter lost, throttle dead).
        # Delete by prio first, then add dst+src.
        for prio, direction in ((t["prio"], "dst"), (t["prio"] + 1, "src")):
            run(["tc", "filter", "del", "dev", "lo", "parent", "1:",
                 "protocol", "ip", "prio", str(prio)])
            run(["tc", "filter", "add", "dev", "lo", "parent", "1:",
                 "protocol", "ip", "prio", str(prio), "u32", "match", "ip",
                 direction, t["ip"] + "/32", "flowid", "1:%d" % t["classid"]])


def write_aux(tiers, block_cn=True):
    inbounds = []
    for kbs in sorted(tiers):
        t = tiers[kbs]
        inbounds.append({"tag": "thr-in-%d" % kbs, "listen": t["ip"], "port": 18080,
                         "protocol": "socks", "settings": {"udp": True}})
    cfg = {"log": {"loglevel": "warning"}, "inbounds": inbounds,
           "routing": {"domainStrategy": "IPOnDemand", "rules": [
               {"type": "field", "domain": ["domain:crewlworkinew.com"], "outboundTag": "blocked"},
               {"type": "field", "domain": ["geosite:google", "domain:gstatic.com"], "outboundTag": "direct-v6"},
               {"type": "field", "ip": ["geoip:private"], "outboundTag": "blocked"},
               {"type": "field", "protocol": ["bittorrent"], "outboundTag": "blocked"}]},
           "outbounds": [{"protocol": "freedom", "tag": "direct", "settings": {"domainStrategy": "UseIP"}},
                         {"protocol": "freedom", "tag": "direct-v6", "settings": {"domainStrategy": "UseIPv6"}},
                         {"protocol": "blackhole", "tag": "blocked", "settings": {}}]}
    if block_cn:
        cfg["routing"]["rules"][2:2] = [
            {"type": "field", "domain": ["geosite:cn"], "outboundTag": "blocked"},
            {"type": "field", "ip": ["geoip:cn"], "outboundTag": "blocked"}]
    old = load_json(AUXJSON, None)
    if old != cfg:
        save_json(AUXJSON, cfg)
        run(["systemctl", "restart", "client-guard-aux"])
        log("aux relay restarted with tiers %s" % sorted(tiers))
        return True
    return False


def read_clients():
    con = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=3)
    con.execute("PRAGMA busy_timeout=5000")
    try:
        clients = {}
        for iid, settings in con.execute("SELECT id, settings FROM inbounds"):
            try:
                obj = json.loads(settings or "{}")
            except Exception:
                continue
            for c in obj.get("clients") or []:
                em = c.get("email")
                if em:
                    clients["%s|%s" % (iid, em)] = {
                        "inbound": iid, "email": em,
                        "enable": bool(c.get("enable", True)),
                        "expiryTime": int(c.get("expiryTime") or 0),
                        # panel speedLimit is natively KB/s
                        "speedLimit": int(c.get("speedLimit") or 0),
                        "totalGB": int(c.get("totalGB") or 0),
                        # over-quota throttle: absent key = ON (default),
                        # only an explicit false in the panel turns it off
                        "quotaThrottle": c.get("quotaThrottle", True) is not False,
                        "quotaSpeed": int(c.get("quotaSpeed") or 0)}
        traffics = {}
        for iid, em, up, down, ten in con.execute(
                "SELECT inbound_id, email, up, down, enable FROM client_traffics"):
            traffics["%s|%s" % (iid, em)] = (int(up or 0), int(down or 0), int(ten or 0))
        return clients, traffics
    finally:
        con.close()


def inbound_tags():
    try:
        c = json.load(open("/usr/local/x-ui/bin/config.json"))
        return {ib.get("port"): ib.get("tag") for ib in c.get("inbounds", []) if ib.get("tag")}
    except Exception:
        return {}


def tier_tag(kbs):
    return "thr-%d" % kbs


def rule_tag(key, kbs):
    return "cg-%s-%d" % (hashlib.sha1(key.encode()).hexdigest()[:10], kbs)


def main():
    os.makedirs(os.path.dirname(STATE), exist_ok=True)
    os.makedirs("/opt/client-guard", exist_ok=True)
    st = load_json(STATE, {})
    st.setdefault("date", time.strftime("%Y-%m-%d"))
    st.setdefault("totals", {})
    st.setdefault("last", {})
    st.setdefault("tiers", {})   # str(kbs) -> {"ip","classid","prio"}
    st.setdefault("guardDisabled", {})  # key -> {"tag","clientCfg"} disabled by guard for daily overage
    st.setdefault("killWatch", {})  # key -> {"until","rounds","kbs"} post-throttle bulk-kill watch
    resolve_api()
    log("client-guard started (date %s, %d tracked clients)" % (st["date"], len(st["totals"])))
    while True:
        _t0=time.time()
        try:
            cycle(st)
        except Exception as e:
            log("cycle error: %r" % e)
        st["_dt"]=max(POLL, time.time()-_t0+POLL)
        save_json(STATE, st)
        time.sleep(POLL)


def cycle(st):
    cfg = load_json(CFG, {})
    def_daily = float(cfg.get("defaultDailyGB", 20))
    def_quota_kbs = int(cfg.get("defaultQuotaKBs", 1024))
    overrides = cfg.get("overrides", {})
    block_cn = cfg.get("blockCN", True) is not False

    clients, traffics = read_clients()
    deltas = {}
    # accumulate daily usage from counter deltas
    for key, (up, down, _ten) in traffics.items():
        cur = up + down
        prev = st["last"].get(key)
        if prev is None:
            delta = 0
        elif cur >= prev:
            delta = cur - prev
        else:
            delta = None  # counter went DOWN: a traffic reset happened
        st["last"][key] = cur
        if key not in clients:
            continue
        if delta is None:
            # Panel-side traffic reset (daily auto-reset or a manual reset):
            # treat it as a clean slate for this client -- clear the guard's
            # daily total and lift any guard daily-disable.
            st["totals"][key] = cur
            if key in st["guardDisabled"]:
                rec = st["guardDisabled"].pop(key)
                c = clients[key]
                try:
                    set_traffic_enable(c["inbound"], c["email"], True)
                    try:
                        api_add_user(rec["tag"], live_email(c["email"], c["inbound"]))
                    except Exception:
                        run(["systemctl", "restart", "x-ui"])
                    log("traffic reset detected: daily-disable lifted for %s" % key)
                except Exception as e:
                    log("reset-restore failed for %s: %r" % (key, e))
            else:
                log("traffic reset detected: daily total cleared for %s" % key)
        else:
            st["totals"][key] = st["totals"].get(key, 0) + delta
            deltas[key] = delta
    for key in list(st["last"]):
        if key not in traffics:
            del st["last"][key]

    tags_by_port = inbound_tags()
    port_by_inbound = {}
    try:
        con = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=3)
        con.execute("PRAGMA busy_timeout=5000")
        for iid, port in con.execute("SELECT id, port FROM inbounds"):
            port_by_inbound[iid] = port
        con.close()
    except Exception:
        pass

    def itag_of(c):
        port = port_by_inbound.get(c["inbound"])
        return tags_by_port.get(port, "inbound-%s" % port)

    def quota_active(c):
        # over-quota throttle governs only clients without a concrete
        # independent limit and with the switch not explicitly off
        return not (c["speedLimit"] > 0) and c["quotaThrottle"]

    def quota_bytes(key, c=None):
        # Daily quota in bytes. Priority: explicit override dailyGB >
        # panel totalGB (the limit the user sets in the panel UI, which
        # resets daily) > defaultDailyGB. This keeps client-guard in sync
        # with the panel: changing totalGB in the panel takes effect here
        # within one poll cycle, no config edit needed.
        ov = overrides.get(key, {})
        if "dailyGB" in ov:
            return float(ov["dailyGB"]) * GIB
        if c is None:
            c = clients.get(key) or {}
        if c.get("totalGB", 0) > 0:
            return float(c["totalGB"])
        return float(def_daily) * GIB

    # day rollover: restore clients the guard disabled yesterday, reset totals
    today = time.strftime("%Y-%m-%d")
    if st["date"] != today:
        log("new day %s: restoring guard-disabled clients, quota counters reset (was %s)"
            % (today, st["date"]))
        need_restart = False
        for key in list(st["guardDisabled"]):
            rec = st["guardDisabled"].pop(key)
            c = clients.get(key)
            if c is None:
                continue  # client deleted meanwhile
            if c["expiryTime"] and c["expiryTime"] < int(time.time() * 1000):
                continue  # expired meanwhile; the panel owns it now
            trow = traffics.get(key)
            if (not quota_active(c)) and c["totalGB"] > 0 and trow is not None \
                    and (trow[0] + trow[1]) >= c["totalGB"]:
                continue  # still over the total cap; the panel keeps it disabled
            try:
                set_traffic_enable(c["inbound"], c["email"], True)
                try:
                    api_add_user(rec["tag"], live_email(c["email"], c["inbound"]))
                except Exception as e:
                    log("adu restore failed for %s (%r); will restart x-ui" % (key, e))
                    need_restart = True
                log("daily-disable lifted: %s" % key)
            except Exception as e:
                log("restore failed for %s: %r" % (key, e))
        if need_restart:
            run(["systemctl", "restart", "x-ui"])
            log("x-ui restarted to restore guard-disabled clients")
        st["date"] = today
        st["totals"] = {}

    # daily overage for clients NOT under the over-quota throttle -> disable
    # (panel-style: client_traffics.enable=0 + live user removal; restored at
    # day rollover above). Clients the guard disabled are remembered so the
    # guard never touches anyone disabled by the panel or the user.
    for key, c in clients.items():
        if not c["enable"]:
            continue
        trow = traffics.get(key)
        if trow is None:
            continue
        if key in st["guardDisabled"]:
            # if the over-quota throttle got switched on meanwhile, restore now
            if quota_active(c) and trow[2] == 0:
                rec = st["guardDisabled"].pop(key)
                try:
                    set_traffic_enable(c["inbound"], c["email"], True)
                    api_add_user(rec["tag"], live_email(c["email"], c["inbound"]))
                    log("daily-disable lifted early (quota throttle enabled): %s" % key)
                except Exception as e:
                    log("early restore failed for %s: %r" % (key, e))
                continue
            if trow[2] == 0:
                continue  # still disabled, nothing to do
            # client came back to life externally while still over the daily
            # quota -> fall through and disable it again
        if quota_active(c):
            continue
        if trow[2] == 0:
            continue  # already disabled by panel/user; not ours to manage
        if st["totals"].get(key, 0) >= quota_bytes(key, c):
            tag = itag_of(c)
            try:
                entry = config_client_entry(tag, live_email(c["email"], c["inbound"]))
                set_traffic_enable(c["inbound"], c["email"], False)
                api_remove_user(tag, live_email(c["email"], c["inbound"]))
                st["guardDisabled"][key] = {"tag": tag, "clientCfg": entry}
                log("daily-quota DISABLE: %s (used %.2f GiB >= %.2f GiB, quota throttle off)"
                    % (key, st["totals"].get(key, 0) / GIB, quota_bytes(key, c) / GIB))
                kill_bulk_conns(key, live_email(c["email"], c["inbound"]),
                                "disable", set(port_by_inbound.values()))
                st["killWatch"][key] = {"until": time.time() + KILL_WATCH_SECONDS,
                                        "rounds": 0, "kbs": 0}
            except Exception as e:
                log("daily-disable failed for %s: %r" % (key, e))

    # desired membership: key -> tier KB/s
    now_ms = int(time.time() * 1000)
    desired = {}
    for key, c in clients.items():
        if not c["enable"]:
            continue
        trow = traffics.get(key)
        if trow is not None and trow[2] == 0:
            continue  # panel traffic-row disabled (expired / over totalGB / manual)
        if c["expiryTime"] and c["expiryTime"] < now_ms:
            continue  # expired: panel owns it; never throttle, stale rules get cleaned
        ov = overrides.get(key, {})
        if c["speedLimit"] > 0:
            # A concrete independent limit takes over completely:
            # the over-quota throttle does not apply to this client at all.
            desired[key] = int(c["speedLimit"])
        elif c["quotaThrottle"]:
            qkbs = int(ov.get("quotaKBs", c["quotaSpeed"] or def_quota_kbs))
            quota = quota_bytes(key, c)
            over_daily = st["totals"].get(key, 0) >= quota
            trow = traffics.get(key)
            over_total = bool(c["totalGB"] > 0 and trow is not None
                              and (trow[0] + trow[1]) >= c["totalGB"])
            if over_daily or over_total:
                desired[key] = qkbs

    # tier resource allocation (stable per tier)
    want_tiers = sorted(set(desired.values()))
    tiers = {}
    used_ip = {v["ip"] for v in st["tiers"].values()}
    used_cls = {v["classid"] for v in st["tiers"].values()}
    for kbs in want_tiers:
        sk = str(kbs)
        if sk in st["tiers"]:
            tiers[kbs] = st["tiers"][sk]
            continue
        n = 11
        while "127.0.0.%d" % n in used_ip:
            n += 1
        ip = "127.0.0.%d" % n
        cls = 100
        while cls in used_cls:
            cls += 1
        t = {"ip": ip, "classid": cls, "prio": 10 + 2 * (cls - 100)}
        st["tiers"][sk] = t
        tiers[kbs] = t
        used_ip.add(ip)
        used_cls.add(cls)
        log("tier %d KB/s provisioned at %s (class %d)" % (kbs, ip, cls))

    if tiers:
        write_aux(tiers, block_cn)
        ensure_tc(tiers)

    tags_by_port = inbound_tags()
    port_by_inbound = {}
    try:
        con = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=3)
        con.execute("PRAGMA busy_timeout=5000")
        for iid, port in con.execute("SELECT id, port FROM inbounds"):
            port_by_inbound[iid] = port
        con.close()
    except Exception:
        pass

    # reconcile xray API state
    have_rules = api_rules()
    have_outs = api_outbounds()
    for kbs in want_tiers:
        tag = tier_tag(kbs)
        if tag not in have_outs:
            try:
                api_add_outbound(tag, tiers[kbs]["ip"])
                log("outbound %s added (-> %s)" % (tag, tiers[kbs]["ip"]))
            except Exception as e:
                log("outbound add failed for %s (%r); will retry next cycle" % (tag, e))
    want_rules = {}
    for key, kbs in desired.items():
        c = clients[key]
        port = port_by_inbound.get(c["inbound"])
        itag = tags_by_port.get(port, "inbound-%s" % port)
        want_rules[rule_tag(key, kbs)] = (itag, live_email(c["email"], c["inbound"]), tier_tag(kbs), key, kbs)
    for tag, (itag, email, otag, key, kbs) in want_rules.items():
        if have_rules.get(tag) != otag:
            try:
                if tag in have_rules:
                    api_remove_rule(tag)
                api_add_rule(tag, itag, email, otag)
                log("throttle ON: %s -> %d KB/s" % (key, kbs))
                kill_bulk_conns(key, email, "throttle",
                                set(port_by_inbound.values()))
                st["killWatch"][key] = {
                    "until": time.time() + KILL_WATCH_SECONDS,
                    "rounds": 0, "kbs": kbs}
            except Exception as e:
                # one flaky adrules must not abort the whole cycle (it used
                # to skip the tail rules and the user-reconcile below)
                log("throttle rule failed for %s (%r); will retry next cycle" % (key, e))
    for tag in list(have_rules):
        if tag.startswith("cg-") and tag not in want_rules:
            try:
                api_remove_rule(tag)
                log("throttle OFF: rule %s removed" % tag)
            except Exception as e:
                log("throttle rule remove failed for %s (%r); will retry next cycle" % (tag, e))

    # template-rule reorder: panel-template rules tagged guard-tpl-*
    # (e.g. RN per-inbound google direct-v4) sit before the appended
    # cg-* throttle rules and would let a capped client's google
    # traffic bypass its throttle (2026-12-17, RN client 12 at
    # 2531 KB/s vs 256 cap). Move them after the cg-* rules by
    # removing and re-appending their bodies from config.json.
    have_rules = api_rules()
    order = list(have_rules)
    cg_idx = [order.index(t) for t in order if t.startswith("cg-")]
    tpl_tags = [t for t in order if t.startswith("guard-tpl-")]
    if cg_idx and tpl_tags and min(order.index(t) for t in tpl_tags) < max(cg_idx):
        try:
            cfg = json.load(open("/usr/local/x-ui/bin/config.json"))
            bodies = {r.get("ruleTag"): r for r in
                      cfg.get("routing", {}).get("rules", [])
                      if str(r.get("ruleTag", "")).startswith("guard-tpl-")}
        except Exception:
            bodies = {}
        for t in tpl_tags:
            if t not in bodies:
                continue
            try:
                api_remove_rule(t)
                api_add_tail_rule(t, bodies[t])
                log("template rule %s moved after throttle rules" % t)
            except Exception as e:
                log("template rule move failed for %s (%r); will retry next cycle" % (t, e))

    # tail-rule maintenance: all cg-* throttle rules first, then the
    # guard tail rules in TAIL_RULES order. Any disorder is fixed by
    # removing the tail rules and re-appending them in order.
    have_rules = api_rules()
    order = list(have_rules)
    tail = tail_rules(block_cn)
    tail_tags = [t for t, _ in tail]
    present = [t for t in tail_tags if t in have_rules]
    cg_idx = [order.index(t) for t in order if t.startswith("cg-")]
    tail_idx = [order.index(t) for t in present]
    stale = [t for t in ("guard-block-cn", "guard-block-cnip")
             if t in have_rules and t not in tail_tags]
    for t in stale:
        try:
            api_remove_rule(t)
            log("tail rule %s removed (blockCN off)" % t)
        except Exception as e:
            log("stale tail remove failed for %s (%r)" % (t, e))
    ok = present == tail_tags and not stale and tail_idx == sorted(tail_idx) \
        and all(have_rules.get(t) == r["outboundTag"] for t, r in tail) \
        and (not cg_idx or not tail_idx or min(tail_idx) > max(cg_idx))
    if not ok:
        failed_remove = set()
        for t in list(present):
            try:
                api_remove_rule(t)
            except Exception as e:
                # remove failed: the rule is still there, skip re-adding it
                # so we don't create a duplicate; next cycle retries order
                log("tail remove failed for %s (%r); will retry next cycle" % (t, e))
                failed_remove.add(t)
        for t, r in tail:
            if t in failed_remove:
                continue  # still present, don't duplicate
            try:
                api_add_tail_rule(t, r)
            except Exception as e:
                log("tail add failed for %s (%r); will retry next cycle" % (t, e))
        log("tail rules re-appended in order: %s" % tail_tags)

    # bulk-kill watch: a throttled/disabled client whose traffic is still
    # growing far above its cap has surviving pre-throttle connections
    # (missed socket, many parallel sockets rotating under the old
    # threshold, reconnect race). Keep killing every cycle until growth
    # actually falls to near the cap -- the old 6-round watch gave up in
    # ~1 minute while the client was still at full speed (2026-12-16).
    # Any capped client still growing fast re-arms the watch even if it
    # was throttled long ago, so enforcement does not depend on catching
    # the transition cycle.
    def over_cap_growth(key, kbs):
        cap_bytes = max(kbs, 0) * 1024 * max(POLL, st.get("_dt", POLL))
        return deltas.get(key, 0) > cap_bytes * 13 // 10 + 2 * 1024 * 1024

    for key, kbs in desired.items():
        c = clients.get(key)
        if c is None:
            continue
        if key in st["killWatch"]:
            st["killWatch"][key]["kbs"]=kbs
        if key not in st["killWatch"] and over_cap_growth(key, kbs):
            log("kill-bulk re-arm %s: capped at %d KB/s but growing "
                "%.0f MiB/cycle" % (key, kbs, deltas.get(key, 0) / 1048576))
            st["killWatch"][key] = {"until": time.time() + KILL_WATCH_SECONDS,
                                    "rounds": 0, "kbs": kbs}
    for key in list(st.get("guardDisabled", {})):
        if key not in st["killWatch"] and over_cap_growth(key, 0):
            st["killWatch"][key] = {"until": time.time() + KILL_WATCH_SECONDS,
                                    "rounds": 0, "kbs": 0}
    for key in list(st.get("killWatch", {})):
        w = st["killWatch"][key]
        c = clients.get(key)
        still_capped = key in desired or key in st.get("guardDisabled", {})
        if c is None or not still_capped or w["rounds"] >= KILL_WATCH_ROUNDS:
            del st["killWatch"][key]
            continue
        if over_cap_growth(key, w["kbs"]):
            w["rounds"] += 1
            w["until"] = time.time() + KILL_WATCH_SECONDS
            log("kill-bulk watch %s: still growing %.0f MiB/cycle over cap, "
                "round %d" % (key, deltas.get(key, 0) / 1048576, w["rounds"]))
            kill_bulk_conns(key, live_email(c["email"], c["inbound"]),
                            "watch", set(port_by_inbound.values()))
        elif time.time() > w["until"]:
            del st["killWatch"][key]

    # user-membership reconciliation: restore any enabled DB client that
    # vanished from live xray (guard/xray API desync). Guard-disabled clients
    # are intentionally removed and are never restored here.
    now_ms = int(time.time() * 1000)
    by_tag = {}
    for key, c in clients.items():
        if not c["enable"]:
            continue
        if key in st.get("guardDisabled", {}):
            continue
        trow = traffics.get(key)
        if trow is not None and trow[2] == 0:
            continue
        if c["expiryTime"] and c["expiryTime"] < now_ms:
            continue
        port = port_by_inbound.get(c["inbound"])
        itag = tags_by_port.get(port, "inbound-%s" % port)
        by_tag.setdefault(itag, []).append(live_email(c["email"], c["inbound"]))
    for itag, emails in by_tag.items():
        try:
            r = api("inbounduser", "-tag=" + itag)
            if r.returncode != 0:
                continue
            d = json.loads(r.stdout)
            present = {u.get("email") for u in d.get("users", [])}
        except Exception:
            continue
        for email in emails:
            if email in present:
                continue
            try:
                api_add_user(itag, email)
                log("user-membership RECONCILED: %s re-added to %s (was missing from live xray)" % (email, itag))
            except Exception as e:
                log("user-reconcile failed for %s/%s: %r" % (itag, email, e))


if __name__ == "__main__":
    main()
