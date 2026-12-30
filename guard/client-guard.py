#!/usr/bin/env python3
"""client-guard: real per-client speed limiting + daily-quota throttle for x-ui.

The Apex panel's speedLimit field is decorative (it only fills Xray policy
one-way-idle timeout fields; measured 2026-11-03: no effect on throughput).
This daemon implements the real thing:

- A client with panel speedLimit > 0 is capped at that value (MB/s) all day.
  That independent cap takes precedence over the quota tier, but it does
  not by itself turn the over-quota behaviour into a disconnect: with
  quotaThrottle on (the default) the client is throttled, never disabled,
  whatever speedLimit says.
- A client without speedLimit gets a daily full-speed allowance
  (default 20 GiB/day); once the day's up+down total passes it, the client
  is capped at the quota tier (default 1 MB/s) until local midnight.
- Only an explicit quotaThrottle=false makes over-quota a disconnect
  (daily disable, restored at local midnight), speedLimit or not.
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
import hashlib, ipaddress, json, os, re, socket, sqlite3, subprocess, sys, tempfile, time

DB = "/etc/x-ui/x-ui.db"
CFG = "/etc/client-guard/config.json"
STATE = "/var/lib/client-guard/state.json"
LOGF = "/var/log/client-guard.log"
AUXJSON = "/opt/client-guard/aux.json"
XRAY = "/usr/local/x-ui/bin/xray-linux-amd64"
APISRV = "127.0.0.1:62789"
POLL = 10
GIB = 1024 ** 3

_GOOGLE_OB_CACHE = [0, "direct"]
def google_outbound():
    """direct-v6 only when the host actually has public IPv6.

    Hosts without public IPv6 (GIA/yxvm/PPFlight/RAKsmart/breayun4837,
    found 2026-12-29) blackholed geosite:google/gstatic for throttled
    clients in the aux relay (and for everyone via the tail rule when
    no template google rule precedes it): node looked dead (EOF on
    generate_204) while non-Google sites worked. ULA (fd00::/8) and
    link-local do not count. Cached 5 min; a host gaining/losing v6
    flips within one cache window and the tail/aux reconcile then
    rewrites the rule (outboundTag mismatch triggers re-append)."""
    now = time.time()
    if now - _GOOGLE_OB_CACHE[0] < 300:
        return _GOOGLE_OB_CACHE[1]
    ob = "direct"
    try:
        r = subprocess.run(["ip", "-6", "-o", "addr", "show", "scope", "global"],
                           capture_output=True, text=True, timeout=5)
        for line in r.stdout.splitlines():
            parts = line.split()
            if "inet6" in parts:
                addr = ipaddress.ip_address(
                    parts[parts.index("inet6") + 1].split("/")[0])
                if addr.is_global:
                    ob = "direct-v6"
                    break
    except Exception:
        pass
    _GOOGLE_OB_CACHE[0] = now
    _GOOGLE_OB_CACHE[1] = ob
    return ob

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
        with open(path) as f:
            return json.load(f)
    except Exception:
        return default


def save_json(path, obj):
    # mkstemp in the target directory: no predictable tmp name to
    # pre-plant as a symlink, and os.replace stays on one filesystem.
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path) or ".",
                               prefix=os.path.basename(path) + ".",
                               suffix=".tmp")
    try:
        with os.fdopen(fd, "w") as f:
            json.dump(obj, f)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
    except Exception:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def _tmp_json(body):
    """Unpredictable /tmp file for an xray api payload (adu bodies carry
    client credentials, so the old fixed /tmp/cg-*.json names were both
    a symlink target and world-readable by umask; mkstemp is 0600).
    Caller unlinks."""
    fd, path = tempfile.mkstemp(prefix="cg-", suffix=".json", dir="/tmp")
    try:
        with os.fdopen(fd, "w") as f:
            json.dump(body, f)
    except Exception:
        try:
            os.unlink(path)
        except OSError:
            pass
        raise
    return path


def resolve_api():
    # The panel's Xray API port comes from the generated config's "api"
    # inbound; fall back to the fleet-standard 62789.
    global APISRV
    try:
        with open("/usr/local/x-ui/bin/config.json") as f:
            c = json.load(f)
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
    p = _tmp_json(body)
    try:
        r = api("ado", p)
    finally:
        try:
            os.unlink(p)
        except OSError:
            pass
    if r.returncode != 0:
        raise RuntimeError("ado %s failed: %s" % (tag, (r.stderr or r.stdout)[:200]))


def api_remove_outbound(tag):
    # Used when pruning a tier so a later re-provision of the same tier
    # re-adds the outbound pointing at its (possibly new) relay IP
    # instead of reusing a stale one. "not found" is success: the goal
    # state (no such outbound) already holds.
    r = api("rmo", tag)
    out = (r.stdout or "") + (r.stderr or "")
    if r.returncode != 0 and "not found" not in out.lower():
        raise RuntimeError("rmo %s failed: %s" % (tag, out[:200]))


def api_add_rule(tag, inbound_tag, email, outbound_tag):
    body = {"routing": {"rules": [{"type": "field", "ruleTag": tag,
                                   "inboundTag": [inbound_tag], "user": [email],
                                   "outboundTag": outbound_tag}]}}
    p = _tmp_json(body)
    try:
        r = api("adrules", "-append", p)
    finally:
        try:
            os.unlink(p)
        except OSError:
            pass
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
                                  "outboundTag": google_outbound()})]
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
    p = _tmp_json({"routing": {"rules": [r2]}})
    try:
        r = api("adrules", "-append", p)
    finally:
        try:
            os.unlink(p)
        except OSError:
            pass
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



def _detour_from_db(inbound_tag, email):
    """Build an adu detour from the panel DB when the generated config
    has no entry for this user.

    That happens when x-ui regenerated config.json while the client
    was settings-disabled (panel strips disabled users from the
    config), then the client was re-enabled: live xray may hold the
    user (panel adu) but config.json does not, so every guard
    force-reconnect/reconcile adu failed with "no config entry" and
    the client was stranded (GIA WangYu + RN 12#2, 2026-12-29).
    email here is the live (suffixed) email; DB stores the raw one.
    Only xray-meaningful client fields are carried over; panel-only
    fields (totalGB, quotaThrottle, ...) must not leak into xray.
    Returns None when the DB has no such inbound/client."""
    raw = email.rsplit("#", 1)[0] if "#" in email else email
    try:
        con = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=3)
        con.execute("PRAGMA busy_timeout=5000")
        try:
            row = con.execute(
                "SELECT port, listen, protocol, settings, stream_settings,"
                " sniffing FROM inbounds WHERE tag=?",
                (inbound_tag,)).fetchone()
        finally:
            con.close()
    except Exception:
        return None
    if not row:
        return None
    port, listen, protocol, settings, stream, sniffing = row
    try:
        obj = json.loads(settings or "{}")
    except Exception:
        return None
    client = None
    for c in obj.get("clients") or []:
        if isinstance(c, dict) and c.get("email") == raw:
            client = {k: c[k] for k in
                      ("id", "password", "flow", "method", "security",
                       "level", "alterId")
                      if c.get(k) not in (None, "")}
            client["email"] = email
            break
    if client is None:
        return None
    obj["clients"] = [client]
    detour = {"port": port, "protocol": protocol, "settings": obj,
              "tag": inbound_tag}
    if listen:
        detour["listen"] = listen
    for key, val in (("streamSettings", stream), ("sniffing", sniffing)):
        try:
            parsed = json.loads(val or "{}")
        except Exception:
            parsed = {}
        if parsed:
            # externalProxy is panel-only; xray rejects/ignores it
            parsed.pop("externalProxy", None)
            detour[key] = parsed
    return detour

def api_add_user(inbound_tag, email):
    # adu only accepts a complete, buildable inbound detour: copy the whole
    # inbound from the generated config and narrow its clients to this user.
    detour = None
    try:
        with open("/usr/local/x-ui/bin/config.json") as f:
            c = json.load(f)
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
        detour = _detour_from_db(inbound_tag, email)
    if detour is None:
        raise RuntimeError("no config entry for %s/%s" % (inbound_tag, email))
    p = _tmp_json({"inbounds": [detour]})
    try:
        r = api("adu", p)
    finally:
        try:
            os.unlink(p)
        except OSError:
            pass
    out = (r.stdout or "") + (r.stderr or "")
    if r.returncode != 0 or "Added 1 user" not in out or not api_user_present(inbound_tag, email):
        raise RuntimeError("adu %s/%s failed: %s" % (inbound_tag, email, out[:200]))


def _sync_settings_enable(con, inbound_id, email, enable):
    """Mirror client_traffics.enable into settings.clients[].enable
    (the flag the panel toggle renders), inside the caller's
    transaction. The panel's auto-disable sync (apex71) flips the
    settings flag to false when it sees an over-total/expired row the
    guard disabled, so a guard restore that only re-enables the
    traffic row leaves the toggle OFF and every later guard cycle
    skipping the client as panel-disabled. Unparseable settings are
    left untouched: the traffic row stays authoritative."""
    row = con.execute("SELECT settings FROM inbounds WHERE id=?",
                      (inbound_id,)).fetchone()
    if not row:
        return
    try:
        obj = json.loads(row[0] or "{}")
    except Exception:
        return
    changed = False
    for c in obj.get("clients") or []:
        if isinstance(c, dict) and c.get("email") == email \
                and c.get("enable", True) is not enable:
            c["enable"] = enable
            changed = True
    if changed:
        con.execute("UPDATE inbounds SET settings=? WHERE id=?",
                    (json.dumps(obj, indent=2, ensure_ascii=False),
                     inbound_id))


def set_traffic_enable(inbound_id, email, enable, sync_settings=False):
    # sync_settings is set on guard RESTORES only. A guard daily-disable
    # deliberately does not flip settings.clients[].enable: that flip is
    # the disable-watchdog's restart trigger, and the guard already
    # removed the live user and killed bulk sockets itself -- flipping
    # it would restart x-ui (dropping every tunnel) for each daily
    # disable. Restores flip it back to true to undo the panel's own
    # auto-disable sync (see _sync_settings_enable).
    con = sqlite3.connect(DB, timeout=5)
    con.execute("PRAGMA busy_timeout=5000")
    try:
        con.execute("BEGIN IMMEDIATE")
        con.execute("UPDATE client_traffics SET enable=? WHERE inbound_id=? AND email=?",
                    (1 if enable else 0, inbound_id, email))
        if sync_settings:
            _sync_settings_enable(con, inbound_id, email, enable)
        con.commit()
    except Exception:
        con.rollback()
        raise
    finally:
        con.close()


def config_client_entry(inbound_tag, email):
    """The protocol-complete client object from the generated xray config."""
    try:
        with open("/usr/local/x-ui/bin/config.json") as f:
            c = json.load(f)
        for ib in c.get("inbounds", []):
            if ib.get("tag") == inbound_tag:
                for cl in (ib.get("settings") or {}).get("clients") or []:
                    if cl.get("email") == email:
                        return cl
    except Exception:
        pass
    return None



def _norm_ip(host):
    """Canonical form for comparing socket peers with access-log
    destinations: an IPv4-mapped IPv6 address (::ffff:a.b.c.d, as ss
    reports it on dual-stack sockets) must match the plain a.b.c.d the
    access log / resolver produced, and vice versa. Non-IP input is
    returned unchanged."""
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        return host
    if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped is not None:
        return str(ip.ipv4_mapped)
    return str(ip)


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
            ips.add(_norm_ip(h))
            continue
        except ValueError:
            pass
        try:
            for info in socket.getaddrinfo(h, None, proto=socket.IPPROTO_TCP):
                ips.add(_norm_ip(info[4][0]))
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


def force_reconnect(key, live_em, allow_readd=True):
    # Throttle transition only (allow_readd=True): brief rmu -> 0.3s ->
    # adu so NEW connections land on the throttle rule. NOTE: rmu does
    # NOT drop already-established connections (proven RN 2026-12-29:
    # 57 kill-watch rounds of rmu+adu while client 12 kept running
    # 1.5-6 MB/s on pre-throttle sockets; only an xray restart cut
    # them). Established bulk sockets are handled by kill_bulk_conns'
    # socket kill below; this is just the user-membership half.
    # allow_readd=False (disable): rmu only, NEVER adu back.
    # Guard against config.json/DB divergence: if adu cannot rebuild the
    # user (no config entry), do NOT rmu -- that would kick the client
    # offline until reconcile. Skip instead.
    # allow_readd=False for a daily-DISABLED client: the user was just
    # removed on purpose, so this must never adu it back (the old code
    # re-added disabled clients whenever the access log was absent,
    # silently undoing the disable). rmu alone is still safe/useful
    # there -- it enforces the removal if anything re-added the user.
    try:
        iid = int(str(key).split("|", 1)[0])
    except Exception:
        return 0
    con = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=3)
    con.execute("PRAGMA busy_timeout=5000")
    try:
        row = con.execute("SELECT port, listen, tag FROM inbounds WHERE id=?",
                          (iid,)).fetchone()
    finally:
        con.close()
    if not row:
        return 0
    port, listen, db_tag = row
    itag = db_tag or inbound_tags().get((_norm_listen(listen), port),
                                        "inbound-%s" % port)
    if allow_readd and config_client_entry(itag, live_em) is None:
        log("force-reconnect %s skipped: no config entry for %s/%s, "
            "rmu would strand client" % (key, itag, live_em))
        return 0
    api_remove_user(itag, live_em)
    if not allow_readd:
        log("force-reconnect %s on %s (rmu only, client disabled, "
            "no access.log)" % (key, itag))
        return 1
    time.sleep(0.3)
    api_add_user(itag, live_em)
    log("force-reconnect %s on %s (rmu+adu, no access.log)" % (key, itag))
    return 1

def _bulk_candidates(inbound_ports, dest_ips=None, min_bytes=None):
    """Established outbound xray bulk sockets, largest first.
    dest_ips given: only peers in that set (precise, access-log
    attributed; ::ffff: mapped forms normalized on both sides).
    dest_ips None: heuristic mode for hosts with access.log off
    (RN, by user order -- do not re-enable it to fix this): every
    large active outbound bulk socket is a candidate. Callers gate
    this on proven over-cap growth (kill-watch) or a high moved-bytes
    floor (throttle transition), so collateral is at most a brief
    reconnect for another bulk transfer."""
    if min_bytes is None:
        min_bytes = KILL_MIN_BYTES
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
            continue
        try:
            lip = ipaddress.ip_address(_norm_ip(lhost))
            pip = ipaddress.ip_address(_norm_ip(phost))
        except ValueError:
            continue
        if lip.is_loopback or pip.is_loopback or pip.is_private \
                or pip.is_link_local:
            continue
        if dest_ips is not None and _norm_ip(phost) not in dest_ips:
            continue
        info = lines[i + 1] if i + 1 < len(lines) else ""
        mb = re.search(r"bytes_received:(\d+)", info)
        ms = re.search(r"bytes_sent:(\d+)", info)
        moved = (int(mb.group(1)) if mb else 0) + \
                (int(ms.group(1)) if ms else 0)
        if moved < min_bytes:
            continue
        mr = re.search(r"lastrcv:(\d+)", info)
        mt = re.search(r"lastsnd:(\d+)", info)
        idle = min(int(mr.group(1)) if mr else 10 ** 9,
                   int(mt.group(1)) if mt else 10 ** 9)
        if idle > KILL_ACTIVE_MS:
            continue
        cands.append((moved, lhost, lport, phost, pport))
    cands.sort(reverse=True)
    return cands


def _kill_candidates(key, reason, cands, tag=""):
    killed = 0
    for moved, lhost, lport, phost, pport in cands[:KILL_MAX]:
        kr = subprocess.run(
            ["ss", "-K", "src", _ss_addr(lhost), "sport", "=", str(lport),
             "dst", _ss_addr(phost), "dport", "=", str(pport)],
            capture_output=True, text=True, timeout=10)
        if kr.returncode == 0:
            killed += 1
            log("kill-bulk %s (%s%s): killed %s:%d -> %s:%d (%.0f MiB moved)"
                % (key, reason, tag, lhost, lport, phost, pport,
                   moved / 1048576))
        else:
            log("kill-bulk %s (%s%s): ss -K failed for %s:%d -> %s:%d (%s)"
                % (key, reason, tag, lhost, lport, phost, pport,
                   (kr.stderr or kr.stdout).strip()[:120]))
    return killed


def kill_bulk_conns(key, live_em, reason, inbound_ports, allow_readd=True):
    """Kill this client's established bulk outbound sockets. Returns count.

    allow_readd=False when the client is daily-disabled: never adu it
    back. reason "disable" forces it off regardless of caller.
    Precise path needs access.log dest IPs. Without them (log off):
    throttle/watch does rmu->0.3s->adu (new conns throttled) PLUS a
    heuristic socket kill of large active bulk sockets -- rmu alone
    does not cut established connections (RN 2026-12-29). Watch rounds
    only run on proven over-cap growth, so the heuristic floor is
    KILL_MIN_BYTES there; at the throttle transition itself the floor
    is 16 MiB to limit collateral before growth is proven."""
    if reason == "disable":
        allow_readd = False
    try:
        dest_ips = _client_dest_ips(live_em)
        if dest_ips:
            killed = _kill_candidates(
                key, reason, _bulk_candidates(inbound_ports, dest_ips))
            if killed:
                return killed
            log("kill-bulk %s (%s): no bulk sockets matched" % (key, reason))
            if reason != "watch":
                return 0
            # watch + proven growth + precise found nothing: fall
            # through to heuristic below
        else:
            force_reconnect(key, live_em, allow_readd=allow_readd)
        floor = KILL_MIN_BYTES if reason in ("watch", "disable") \
            else 16 * 1024 * 1024
        cands = _bulk_candidates(inbound_ports, None, floor)
        if not cands:
            log("kill-bulk %s (%s, no-access-log heuristic): "
                "no bulk sockets" % (key, reason))
            return 0
        return _kill_candidates(key, reason, cands,
                                tag=", no-access-log heuristic")
    except Exception as e:
        log("kill-bulk %s (%s) error: %r" % (key, reason, e))
        return 0

def run(cmd):
    return subprocess.run(cmd, capture_output=True, text=True, timeout=15)


def _tc_existing_filters():
    """{prio: [(flowid_classid, match_hex, mask_hex, at_offset), ...]}
    parsed from `tc filter show`. Empty dict if tc cannot be read --
    callers then fall back to delete+add, the old behaviour."""
    try:
        r = run(["tc", "filter", "show", "dev", "lo", "parent", "1:"])
    except Exception:
        return {}
    if r.returncode != 0:
        return {}
    out = {}
    cur = None
    for line in r.stdout.splitlines():
        m = re.search(r"\bpref (\d+)\b.*\bflowid 1:(\d+)\b", line)
        if m:
            cur = (int(m.group(1)), int(m.group(2)))
            continue
        m = re.search(r"\bmatch ([0-9a-fA-F]+)/([0-9a-fA-F]+) at (\d+)\b", line)
        if m and cur is not None:
            prio, classid = cur
            out.setdefault(prio, []).append(
                (classid, m.group(1).lower(), m.group(2).lower(),
                 int(m.group(3))))
            cur = None
    return out


def _tc_filter_ok(existing, prio, direction, ip, classid):
    # u32 match ip dst lands at IPv4 header offset 16, src at 12.
    want_at = 16 if direction == "dst" else 12
    try:
        want_hex = socket.inet_aton(ip).hex()
    except OSError:
        return False
    return existing.get(prio) == [(classid, want_hex, "ffffffff", want_at)]


def _tc_remove_tier(t):
    """Drop a pruned tier's filters and HTB class from lo."""
    try:
        for prio in (t["prio"], t["prio"] + 1):
            run(["tc", "filter", "del", "dev", "lo", "parent", "1:",
                 "protocol", "ip", "prio", str(prio)])
        run(["tc", "class", "del", "dev", "lo", "parent", "1:",
             "classid", "1:%d" % t["classid"]])
    except Exception:
        pass


def _tc_rate_kbit(tok):
    m = re.match(r"([0-9.]+)([KMG]?)bit$", tok or "")
    if not m:
        return None
    mult = {"": 0.001, "K": 1, "M": 1000, "G": 1000000}[m.group(2)]
    return round(float(m.group(1)) * mult)


def _tc_existing_classes():
    """{classid: rate_kbit} from `tc class show`. {} if unreadable."""
    try:
        r = run(["tc", "class", "show", "dev", "lo", "parent", "1:"])
    except Exception:
        return {}
    if r.returncode != 0:
        return {}
    out = {}
    for line in r.stdout.splitlines():
        m = re.search(r"\bclass htb 1:(\d+)\b.*\brate (\S+)", line)
        if m:
            out[int(m.group(1))] = _tc_rate_kbit(m.group(2))
    return out


def _tc_qdisc_ok():
    try:
        r = run(["tc", "qdisc", "show", "dev", "lo"])
    except Exception:
        return False
    # "qdisc htb 1: root ... default 0x3e7" (999) or "default 999"
    return r.returncode == 0 and "htb 1:" in r.stdout and \
        ("default 0x3e7" in r.stdout or "default 999" in r.stdout)


def ensure_tc(tiers):
    """tiers: {tierKBs: {"ip":..., "classid": int, "prio": int}}"""
    # Steady state touches NOTHING: read qdisc/classes/filters first
    # and only replace what actually differs (tier added/removed or
    # rate changed). The old code ran qdisc+class replace every 10s
    # cycle and filter del+add every cycle, leaving recurring
    # unshaped windows. class/filter replace is in-place (no window);
    # filter del+add now happens only on a real change.
    if not _tc_qdisc_ok():
        run(["tc", "qdisc", "replace", "dev", "lo", "root", "handle", "1:", "htb", "default", "999"])
    classes = _tc_existing_classes()
    if classes.get(999) != 10000000:
        run(["tc", "class", "replace", "dev", "lo", "parent", "1:", "classid", "1:999",
             "htb", "rate", "10000mbit"])
    existing = _tc_existing_filters()
    for kbs, t in tiers.items():
        kbit = max(8, round(kbs * 8))
        if classes.get(t["classid"]) != kbit:
            run(["tc", "class", "replace", "dev", "lo", "parent", "1:",
                 "classid", "1:%d" % t["classid"], "htb", "rate", "%dkbit" % kbit, "ceil", "%dkbit" % kbit, "burst", "256kb", "cburst", "256kb"])
        # tc filter replace without a handle accumulates duplicates every
        # cycle (2220 filters seen on RN, src filter lost, throttle dead),
        # so filters are delete-by-prio + add -- but only when the live
        # filter is not already exactly the desired one. The old code
        # deleted and re-added every filter every 10s cycle, leaving a
        # recurring window with no filter (unshaped relay traffic) even
        # in steady state; a handle-based replace would close it too,
        # but the u32 handle syntax could not be verified against a
        # kernel with tc support, so steady state now touches nothing
        # and the del/add window exists only on an actual change (or
        # when duplicates/wrong filters need cleaning).
        for prio, direction in ((t["prio"], "dst"), (t["prio"] + 1, "src")):
            if _tc_filter_ok(existing, prio, direction, t["ip"], t["classid"]):
                continue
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
               {"type": "field", "domain": ["geosite:google", "domain:gstatic.com"], "outboundTag": google_outbound()},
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
        # apex86: manual-disable marker (panel toggle off). Absent on
        # pre-apex86 DBs; restores then fall back to settings enable.
        try:
            for iid, em, md in con.execute(
                    "SELECT inbound_id, email, manual_disabled FROM client_traffics"):
                k = "%s|%s" % (iid, em)
                if k in clients:
                    clients[k]["manualDisabled"] = bool(md)
        except Exception:
            pass
        return clients, traffics
    finally:
        con.close()


def _norm_listen(listen):
    # Wildcard listens are spelled "", "0.0.0.0", "::" or "::0"
    # depending on whether the DB or the generated config wrote them;
    # they all mean the same socket for tag lookup. A specific listen
    # address is kept verbatim -- it is what disambiguates two
    # inbounds sharing one port.
    listen = str(listen or "").strip().strip("[]")
    return "" if listen in ("", "0.0.0.0", "::", "::0") else listen


def inbound_tags():
    """{(normalized_listen, port): tag} from the generated xray config.

    Keying by port alone (the old code) collides when two inbounds
    share a port on different listen addresses -- the panel tags those
    inbound-<listen>:<port> -- and the guard then throttled/restored
    users on whichever inbound won the dict slot. Callers prefer the
    DB tag (unique per inbound) and use this only as a fallback."""
    try:
        with open("/usr/local/x-ui/bin/config.json") as f:
            c = json.load(f)
        return {(_norm_listen(ib.get("listen")), ib.get("port")): ib.get("tag")
                for ib in c.get("inbounds", []) if ib.get("tag")}
    except Exception:
        return {}


def read_inbound_meta():
    """({inbound_id: port}, {inbound_id: listen}, {inbound_id: tag})
    from the panel DB; empty dicts on read failure."""
    port_by, listen_by, tag_by = {}, {}, {}
    try:
        con = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=3)
        con.execute("PRAGMA busy_timeout=5000")
        try:
            for iid, port, listen, tag in con.execute(
                    "SELECT id, port, listen, tag FROM inbounds"):
                port_by[iid] = port
                listen_by[iid] = listen
                tag_by[iid] = tag
        finally:
            con.close()
    except Exception:
        pass
    return port_by, listen_by, tag_by


def tier_tag(kbs):
    return "thr-%d" % kbs


def rule_tag(key, kbs):
    return "cg-%s-%d" % (hashlib.sha1(key.encode()).hexdigest()[:10], kbs)


# Seconds between the starts of the last two cycles, i.e. the real
# interval the traffic deltas in cycle() were accumulated over
# (POLL + however long the previous cycle itself took). Kept in
# memory only: the old code persisted it as st["_dt"], so after a
# restart/downtime the first cycle judged growth against a stale
# interval from before the outage.
_CYCLE_DT = POLL


def main():
    global _CYCLE_DT
    os.makedirs(os.path.dirname(STATE), exist_ok=True)
    os.makedirs("/opt/client-guard", exist_ok=True)
    st = load_json(STATE, {})
    st.setdefault("date", time.strftime("%Y-%m-%d"))
    st.setdefault("totals", {})
    st.setdefault("last", {})
    st.setdefault("tiers", {})   # str(kbs) -> {"ip","classid","prio"}
    st.setdefault("guardDisabled", {})  # key -> {"tag","clientCfg"} disabled by guard for daily overage
    st.setdefault("killWatch", {})  # key -> {"until","rounds","kbs"} post-throttle bulk-kill watch
    st.pop("_dt", None)  # legacy persisted interval; see _CYCLE_DT
    resolve_api()
    log("client-guard started (date %s, %d tracked clients)" % (st["date"], len(st["totals"])))
    prev_t0 = None
    while True:
        t0 = time.time()
        if prev_t0 is not None:
            _CYCLE_DT = max(POLL, t0 - prev_t0)
        prev_t0 = t0
        try:
            cycle(st)
        except Exception as e:
            log("cycle error: %r" % e)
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
                if c.get("manualDisabled") or not c["enable"]:
                    log("traffic reset: daily-disable record dropped for %s, "
                        "client manually disabled, not restored" % key)
                else:
                    try:
                        set_traffic_enable(c["inbound"], c["email"], True,
                                           sync_settings=True)
                        try:
                            if not api_user_present(rec["tag"],
                                                    live_email(c["email"], c["inbound"])):
                                api_add_user(rec["tag"], live_email(c["email"], c["inbound"]))
                        except Exception:
                            run(["systemctl", "restart", "x-ui"])
                        log("traffic reset detected: daily-disable lifted for %s" % key)
                    except Exception as e:
                        st["guardDisabled"][key] = rec  # retry next cycle
                        log("reset-restore failed for %s: %r" % (key, e))
            else:
                log("traffic reset detected: daily total cleared for %s" % key)
        else:
            st["totals"][key] = st["totals"].get(key, 0) + delta
            deltas[key] = delta
    for key in list(st["last"]):
        if key not in traffics:
            del st["last"][key]

    tags_by_lp = inbound_tags()
    port_by_inbound, listen_by_inbound, tag_by_inbound = read_inbound_meta()

    def itag_of(c):
        # DB tag first (unique per inbound, and the live tag after an
        # edit); generated-config lookup keyed by (listen, port) as
        # fallback -- never by port alone, which collides for
        # same-port inbounds on different listen addresses.
        iid = c["inbound"]
        port = port_by_inbound.get(iid)
        return (tag_by_inbound.get(iid)
                or tags_by_lp.get((_norm_listen(listen_by_inbound.get(iid)), port))
                or "inbound-%s" % port)

    def quota_active(c):
        # The over-quota THROTTLE switch alone decides throttle vs
        # disconnect. speedLimit must not leak into this: the old
        # `not speedLimit>0 and quotaThrottle` made every client with
        # an independent limit quota-inactive, so at the daily quota
        # (totalGB, or the default daily allowance when totalGB==0)
        # it was DISABLED outright even with quotaThrottle on.
        # speedLimit precedence lives in the desired-tier selection
        # below (independent cap wins over the quota tier), not here.
        return bool(c["quotaThrottle"])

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
            over_total = bool(c["totalGB"] > 0 and trow is not None
                              and (trow[0] + trow[1]) >= c["totalGB"])
            if (not quota_active(c)) and over_total:
                continue  # still over the total cap; the panel keeps it disabled
            if c.get("manualDisabled"):
                log("daily-disable not restored for %s: manually disabled" % key)
                continue
            if not c["enable"] and not (quota_active(c) and over_total):
                # Settings flag off without the panel auto-disable
                # signature (over total while quotaThrottle was off,
                # since turned on): a manual/panel disable that
                # happened while guard-disabled. Restoring would
                # re-add the live user behind an OFF toggle.
                log("daily-disable not restored for %s: settings enable "
                    "is off (manual/panel disable)" % key)
                continue
            try:
                set_traffic_enable(c["inbound"], c["email"], True,
                                   sync_settings=True)
                tag = itag_of(c)
                try:
                    if not api_user_present(tag, live_email(c["email"], c["inbound"])):
                        api_add_user(tag, live_email(c["email"], c["inbound"]))
                except Exception as e:
                    log("adu restore failed for %s (%r); will restart x-ui" % (key, e))
                    need_restart = True
                log("daily-disable lifted: %s" % key)
            except Exception as e:
                st["guardDisabled"][key] = rec  # retry next cycle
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
        trow = traffics.get(key)
        if trow is None:
            continue
        if key in st["guardDisabled"]:
            over_total = bool(c["totalGB"] > 0
                              and (trow[0] + trow[1]) >= c["totalGB"])
            # If the over-quota throttle got switched on meanwhile,
            # restore now. The settings flag may be false from the
            # panel's auto-disable sync (only possible over total
            # while quotaThrottle was off); that signature is not a
            # manual disable -- a manual toggle-off of an over-total
            # client whose toggle already showed OFF is not a thing.
            if quota_active(c) and trow[2] == 0 and not c.get("manualDisabled") and (c["enable"] or over_total):
                rec = st["guardDisabled"].pop(key)
                try:
                    set_traffic_enable(c["inbound"], c["email"], True,
                                       sync_settings=True)
                    tag = itag_of(c)
                    if not api_user_present(tag, live_email(c["email"], c["inbound"])):
                        api_add_user(tag, live_email(c["email"], c["inbound"]))
                    log("daily-disable lifted early (quota throttle enabled): %s" % key)
                except Exception as e:
                    st["guardDisabled"][key] = rec  # retry next cycle
                    log("early restore failed for %s: %r" % (key, e))
                continue
            if trow[2] == 0:
                continue  # still disabled, nothing to do
            if quota_active(c):
                # Came back externally (panel toggle/reset) with the
                # throttle on: the guard-disable record is stale.
                # Dropping it matters -- a stale record would make
                # the kill-watch treat a throttled client as disabled
                # and day-rollover "restore" an already-live user.
                st["guardDisabled"].pop(key)
                log("daily-disable record dropped for %s: client re-enabled "
                    "externally, quota throttle on" % key)
                continue
            # client came back to life externally while still over the daily
            # quota -> fall through and disable it again
        if not c["enable"]:
            continue
        if quota_active(c):
            continue
        if trow[2] == 0:
            continue  # already disabled by panel/user; not ours to manage
        if key in st["guardDisabled"] \
                and st["totals"].get(key, 0) < quota_bytes(key, c):
            # Re-enabled externally and back under the daily quota:
            # stale record (it would block user-membership reconcile).
            st["guardDisabled"].pop(key)
            log("daily-disable record dropped for %s: client re-enabled "
                "externally, under daily quota" % key)
            continue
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
                                "disable", set(port_by_inbound.values()),
                                allow_readd=False)
                st["killWatch"][key] = {"until": time.time() + KILL_WATCH_SECONDS,
                                        "rounds": 0, "kbs": 0}
            except Exception as e:
                log("daily-disable failed for %s: %r" % (key, e))

    # desired membership: key -> tier KB/s
    now_ms = int(time.time() * 1000)
    desired = {}
    for key, c in clients.items():
        if key in st["guardDisabled"]:
            # Daily-disabled (possibly seconds ago in this same cycle:
            # the traffics snapshot still shows enable=1). Never
            # throttle-rule a disabled client -- the rule-add bulk
            # kill's no-access-log fallback would adu the user back.
            continue
        if not c["enable"]:
            continue
        trow = traffics.get(key)
        if trow is not None and trow[2] == 0:
            continue  # panel traffic-row disabled (expired / over totalGB / manual)
        if c["expiryTime"] and c["expiryTime"] < now_ms:
            continue  # expired: panel owns it; never throttle, stale rules get cleaned
        ov = overrides.get(key, {})
        if c["speedLimit"] > 0:
            # A concrete independent limit takes precedence as the
            # cap tier (over-quota does not drop the client to the
            # quota tier) -- but with quotaThrottle on it is still
            # only ever throttled, never daily-disabled (quota_active
            # above); with quotaThrottle off the disable loop owns it.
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

    # Tier resource allocation (stable per tier while wanted), with
    # pruning: tiers nobody wants any more used to leak forever --
    # state entry, aux relay inbound, HTB class/filters and the xray
    # outbound all stayed, and their 127.0.0.x/classid stayed reserved.
    # Pruning removes tc + outbound and frees the allocation; if the
    # outbound cannot be removed the allocation is KEPT reserved (its
    # ip must not be handed to another tier while a stale outbound
    # still points at it) and pruning retries next cycle.
    def _tier_valid(t):
        try:
            ip = ipaddress.ip_address(t["ip"])
            cls = int(t["classid"])
            prio = int(t["prio"])
        except Exception:
            return False
        return (str(ip).startswith("127.0.0.")
                and 11 <= int(str(ip).rsplit(".", 1)[1]) <= 254
                and cls > 0 and cls != 999 and prio >= 0)

    want_tiers = sorted(set(desired.values()))
    want_set = set(want_tiers)
    pruned_any = False
    bad_tiers = set()  # wanted but unusable allocation, outbound stuck
    for sk in list(st["tiers"]):
        t = st["tiers"][sk]
        try:
            kbs = int(sk)
        except Exception:
            kbs = None
        if kbs in want_set and _tier_valid(t):
            continue
        pruned_any = True
        _tc_remove_tier(t)
        try:
            if kbs is not None:
                api_remove_outbound(tier_tag(kbs))
        except Exception as e:
            if kbs in want_set:
                bad_tiers.add(kbs)
            if isinstance(t, dict) and not t.get("pruneFailed"):
                t["pruneFailed"] = True
                log("tier %s prune incomplete (%r); allocation kept "
                    "reserved, will retry" % (sk, e))
            continue
        del st["tiers"][sk]
        log("tier %s KB/s pruned (no longer wanted or invalid allocation)" % sk)

    tiers = {}
    used_ip = {v["ip"] for v in st["tiers"].values() if isinstance(v, dict) and "ip" in v}
    used_cls = {v["classid"] for v in st["tiers"].values()
                if isinstance(v, dict) and "classid" in v}
    for kbs in want_tiers:
        if kbs in bad_tiers:
            continue
        sk = str(kbs)
        if sk in st["tiers"]:
            tiers[kbs] = st["tiers"][sk]
            if isinstance(tiers[kbs], dict):
                tiers[kbs].pop("pruneFailed", None)
            continue
        n = 11
        while "127.0.0.%d" % n in used_ip:
            n += 1
        if n > 254:
            # 127.0.0.255+ is not a usable relay address; fail open
            # for this tier rather than provision a broken one.
            log("tier %d KB/s NOT provisioned: no free 127.0.0.x relay "
                "address (<=254)" % kbs)
            continue
        ip = "127.0.0.%d" % n
        cls = 100
        while cls in used_cls or cls == 999:
            # 999 is the HTB default class; a tier landing on it would
            # overwrite the default rate and cap all unshaped traffic.
            cls += 1
        t = {"ip": ip, "classid": cls, "prio": 10 + 2 * (cls - 100)}
        st["tiers"][sk] = t
        tiers[kbs] = t
        used_ip.add(ip)
        used_cls.add(cls)
        log("tier %d KB/s provisioned at %s (class %d)" % (kbs, ip, cls))
    if len(tiers) != len(want_tiers):
        # Unprovisionable tiers: drop those clients from desired
        # (fail open) instead of pointing rules at a missing/stale
        # outbound, which would blackhole them.
        desired = {k: v for k, v in desired.items() if v in tiers}
        want_tiers = sorted(tiers)

    if tiers or pruned_any:
        write_aux(tiers, block_cn)
        ensure_tc(tiers)

    tags_by_lp = inbound_tags()
    port_by_inbound, listen_by_inbound, tag_by_inbound = read_inbound_meta()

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
        want_rules[rule_tag(key, kbs)] = (itag_of(c), live_email(c["email"], c["inbound"]), tier_tag(kbs), key, kbs)
    for tag, (itag, email, otag, key, kbs) in want_rules.items():
        if have_rules.get(tag) != otag:
            try:
                if tag in have_rules:
                    api_remove_rule(tag)
                api_add_rule(tag, itag, email, otag)
                log("throttle ON: %s -> %d KB/s" % (key, kbs))
                kill_bulk_conns(key, email, "throttle",
                                set(port_by_inbound.values()),
                                allow_readd=key not in st.get("guardDisabled", {}))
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
            # NOT named cfg: that is the guard config dict for this
            # cycle, and shadowing it here would corrupt any later
            # use in the cycle.
            with open("/usr/local/x-ui/bin/config.json") as f:
                tpl_cfg = json.load(f)
            bodies = {r.get("ruleTag"): r for r in
                      tpl_cfg.get("routing", {}).get("rules", [])
                      if str(r.get("ruleTag", "")).startswith("guard-tpl-")}
        except Exception:
            bodies = {}
        for t in tpl_tags:
            if bodies.get(t, {}).get("outboundTag") == "api" or "api" in bodies.get(t, {}).get("inboundTag", []):
                continue  # never move api rule: removing it kills xray api
            if t not in bodies:
                # No body to re-append: removing it would lose the
                # rule for good, leaving it lets capped traffic
                # bypass via this rule. Leave it and say so.
                log("template rule %s has no body in config.json; "
                    "leaving it in place (throttle bypass possible)" % t)
                continue
            try:
                api_remove_rule(t)
            except Exception as e:
                log("template rule move failed for %s (%r); will retry next cycle" % (t, e))
                continue
            # Removed: the re-append MUST land. Unlike tail/cg rules
            # this does not self-heal next cycle -- tpl_tags comes
            # from live rules, so a lost template rule is never
            # noticed again. Retry once immediately, then log loudly.
            for attempt in range(2):
                try:
                    api_add_tail_rule(t, bodies[t])
                    log("template rule %s moved after throttle rules" % t)
                    break
                except Exception as e:
                    if attempt == 0:
                        log("template rule %s re-append failed (%r); "
                            "retrying once" % (t, e))
                        time.sleep(1)
                    else:
                        log("template rule %s LOST: removed but re-append "
                            "failed twice (%r); xray restart or template "
                            "reload needed to restore it" % (t, e))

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
        cap_bytes = max(kbs, 0) * 1024 * max(POLL, _CYCLE_DT)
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
                            "watch", set(port_by_inbound.values()),
                            allow_readd=key not in st.get("guardDisabled", {}))
        elif time.time() > w["until"]:
            del st["killWatch"][key]

    # user-membership reconciliation: restore any enabled DB client that
    # vanished from live xray (guard/xray API desync), and remove any
    # double-disabled client still present live. Guard-disabled clients
    # are intentionally removed and are never restored here.
    #
    # Fresh DB read, not the cycle-start snapshot: the snapshot version
    # re-added clients disabled DURING the cycle (panel toggle-off ->
    # live RemoveUser -> guard tail saw snapshot enable=True + live
    # missing -> adu back; skyline/zouter non-opt-8, 2026-12-29), and
    # with no removal sweep the leak ran until xray restart. Re-adds
    # additionally require the client to be missing in two consecutive
    # cycles (legit restores just land ~10s later); removals require
    # BOTH settings enable and client_traffics enable off, so a
    # quota-throttle client the panel auto-disable-synced (settings
    # off, traffic row on) is never swept.
    try:
        fresh_clients, fresh_traffics = read_clients()
    except Exception:
        fresh_clients, fresh_traffics = clients, traffics
    inbound_enabled = {}
    try:
        con = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=3)
        con.execute("PRAGMA busy_timeout=5000")
        try:
            inbound_enabled = {iid: bool(en) for iid, en in con.execute(
                "SELECT id, enable FROM inbounds")}
        finally:
            con.close()
    except Exception:
        inbound_enabled = {}
    now_ms = int(time.time() * 1000)
    by_tag = {}
    remove_by_tag = {}
    for key, c in fresh_clients.items():
        if not inbound_enabled.get(c["inbound"], True):
            continue
        trow = fresh_traffics.get(key)
        live = live_email(c["email"], c["inbound"])
        if (not c["enable"] and trow is not None and trow[2] == 0) \
                or key in st.get("guardDisabled", {}):
            remove_by_tag.setdefault(itag_of(c), []).append(live)
            continue
        if not c["enable"]:
            continue
        if trow is not None and trow[2] == 0:
            continue
        if c["expiryTime"] and c["expiryTime"] < now_ms:
            continue
        if (not c.get("quotaThrottle", True) and c.get("totalGB", 0) > 0
                and trow is not None
                and (trow[0] + trow[1]) >= c.get("totalGB", 0)):
            continue  # over total, throttle off: panel owns the disable
        by_tag.setdefault(itag_of(c), []).append(live)
    missing = st.setdefault("reconcileMissing", {})
    seen_missing = set()
    for itag in set(by_tag) | set(remove_by_tag):
        try:
            r = api("inbounduser", "-tag=" + itag)
            if r.returncode != 0:
                continue
            d = json.loads(r.stdout)
            present = {u.get("email") for u in d.get("users", [])}
        except Exception:
            continue
        for email in remove_by_tag.get(itag, []):
            if email not in present:
                continue
            try:
                api_remove_user(itag, email)
                log("user-membership RECONCILED: %s removed from %s "
                    "(disabled in DB but present in live xray)"
                    % (email, itag))
            except Exception as e:
                log("user-remove failed for %s/%s: %r" % (itag, email, e))
        for email in by_tag.get(itag, []):
            if email in present:
                continue
            mkey = "%s|%s" % (itag, email)
            seen_missing.add(mkey)
            missing[mkey] = missing.get(mkey, 0) + 1
            if missing[mkey] < 2:
                continue  # debounce: confirm missing next cycle too
            try:
                api_add_user(itag, email)
                log("user-membership RECONCILED: %s re-added to %s (was missing from live xray)" % (email, itag))
                missing.pop(mkey, None)
            except Exception as e:
                log("user-reconcile failed for %s/%s: %r" % (itag, email, e))
    for mkey in list(missing):
        if mkey not in seen_missing:
            del missing[mkey]

if __name__ == "__main__":
    main()
