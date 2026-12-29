#!/usr/bin/env python3
"""disable-watchdog: make panel client-disable take effect in real time.

Xray never terminates established connections when a user is disabled or
removed, so a disabled client can keep proxying on its existing tunnels
indefinitely (seen live on RN, 2026-11-03: client 55 kept downloading at
~2.4 MB/s after being disabled in the panel). This watcher polls the 3x-ui
database every 5s; when a client (or a whole inbound) flips from enabled to
disabled, or an enabled client is deleted, it restarts x-ui once, which drops
every Xray tunnel and makes the disable effective immediately.

Panel AUTO-disable (quota exhausted with quotaThrottle explicitly off, or
expired) is not a restart trigger: the panel syncs settings enable=false
for those (apex71), which used to look exactly like a manual disable here
and restart x-ui -- dropping every tunnel -- on each quota/expiry event,
where the guard's bulk-kill already handles the offending client. The two
cannot be told apart by the enable flags alone (a manual panel toggle
also sets both settings and client_traffics enable=false), so the
snapshot records the auto-disable signature from the traffic row
(expired, or over total with quotaThrottle explicitly false, traffic
row disabled) and flips carrying it are suppressed. A manual disable of
a client already in that state is suppressed too -- the panel would
auto-disable it on its next job cycle anyway.

Guards:
- the snapshot is persisted, so a watcher restart does not miss flips;
- no action while x-ui is intentionally stopped (maintenance windows);
- 60s cooldown between restarts; DB read errors are skipped, never fatal.
Test hooks: WATCHDOG_NORESTART=1 logs instead of restarting; creating
/tmp/watchdog-test-trigger forces one trigger cycle.
"""
import json, os, sqlite3, subprocess, tempfile, time

DB = os.environ.get("WATCHDOG_DB", "/etc/x-ui/x-ui.db")
STATE = os.environ.get("WATCHDOG_STATE", "/var/lib/disable-watchdog/state.json")
LOGF = os.environ.get("WATCHDOG_LOG", "/var/log/disable-watchdog.log")
NORESTART = os.environ.get("WATCHDOG_NORESTART") == "1"
TRIGGER = "/tmp/watchdog-test-trigger"
POLL = 5
COOLDOWN = 60


def log(msg):
    line = time.strftime("%Y-%m-%d %H:%M:%S") + " " + msg
    try:
        with open(LOGF, "a") as f:
            f.write(line + "\n")
    except OSError:
        pass
    print(line, flush=True)


def snapshot():
    con = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=2)
    con.execute("PRAGMA busy_timeout=2000")
    try:
        clients, inbounds, quota_off = {}, {}, set()
        for iid, settings, enable in con.execute("SELECT id, settings, enable FROM inbounds"):
            inbounds[str(iid)] = bool(enable)
            try:
                obj = json.loads(settings or "{}")
            except Exception:
                obj = {}
            for c in obj.get("clients") or []:
                if not isinstance(c, dict):
                    continue
                em = c.get("email")
                if em:
                    key = "%s|%s" % (iid, em)
                    clients[key] = bool(c.get("enable", True))
                    # Only an explicit false means over-quota disconnect;
                    # absent/true is the throttle default.
                    if c.get("quotaThrottle") is False:
                        quota_off.add(key)
        # Panel auto-disable signature, mirroring the panel's own
        # candidate query: traffic row disabled AND (expired OR
        # (over total AND quotaThrottle explicitly off)).
        auto = {}
        try:
            now_ms = int(time.time() * 1000)
            for iid, em, up, down, total, expiry, ten in con.execute(
                    "SELECT inbound_id, email, up, down, total, "
                    "expiry_time, enable FROM client_traffics"):
                key = "%s|%s" % (iid, em)
                # >0 guards: negative expiry means "starts on first
                # use" in the panel, never already-expired.
                expired = bool(expiry) and expiry > 0 and expiry <= now_ms
                over = bool(total) and total > 0 \
                    and (up or 0) + (down or 0) >= total \
                    and key in quota_off
                auto[key] = bool(not ten and (expired or over))
        except Exception:
            auto = {}  # no traffic table: old behaviour, nothing suppressed
        return {"clients": clients, "inbounds": inbounds, "auto": auto}
    finally:
        con.close()


def diffs(old, new):
    """(restart_events, suppressed_auto_disables) between snapshots."""
    out, suppressed = [], []
    for k, v in (old.get("clients") or {}).items():
        if v and not new["clients"].get(k, False):
            if (new.get("auto") or {}).get(k):
                suppressed.append("client %s auto-disabled (quota/expiry)" % k)
            else:
                out.append("client %s disabled/removed" % k)
    for k, v in (old.get("inbounds") or {}).items():
        if v and not new["inbounds"].get(k, False):
            out.append("inbound %s disabled/removed" % k)
    return out, suppressed


def save_state(obj):
    # Atomic: mkstemp in the state directory + fsync + os.replace, so
    # a crash/power loss mid-write cannot leave a truncated state file
    # (which would silently reset the baseline and miss flips).
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(STATE) or ".",
                               prefix=os.path.basename(STATE) + ".",
                               suffix=".tmp")
    try:
        with os.fdopen(fd, "w") as f:
            json.dump(obj, f)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, STATE)
    except Exception:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def xui_active():
    try:
        return subprocess.run(["systemctl", "is-active", "--quiet", "x-ui"],
                              timeout=10).returncode == 0
    except Exception as e:
        # systemctl itself wedged/missing is not "intentionally
        # stopped": proceed to the (timeout-bounded) restart attempt
        # and let its result be logged.
        log("systemctl is-active failed (%r); assuming x-ui active" % e)
        return True


def main():
    os.makedirs(os.path.dirname(STATE), exist_ok=True)
    prev = None
    if os.path.exists(STATE):
        try:
            with open(STATE) as f:
                prev = json.load(f)
        except Exception:
            prev = None
    if prev is None:
        try:
            prev = snapshot()
        except Exception as e:
            log("baseline snapshot failed: %r" % e)
            prev = {"clients": {}, "inbounds": {}, "auto": {}}
        log("baseline: %d clients, %d inbounds" % (len(prev["clients"]), len(prev["inbounds"])))
    last_restart = 0.0
    while True:
        try:
            cur = snapshot()
        except Exception:
            time.sleep(POLL)
            continue
        events, suppressed = diffs(prev, cur)
        if suppressed:
            log("not restarting for panel auto-disable: %s"
                % "; ".join(suppressed))
        if os.path.exists(TRIGGER):
            events = events + ["test trigger file"]
            try:
                os.remove(TRIGGER)
            except OSError:
                pass
        prev = cur
        try:
            save_state(prev)
        except OSError:
            pass
        if events:
            now = time.time()
            if not xui_active():
                log("detected %s but x-ui is stopped; not restarting" % "; ".join(events))
            elif now - last_restart < COOLDOWN:
                log("detected %s but in cooldown; skipped" % "; ".join(events))
            elif NORESTART:
                log("TRIGGER (dry-run): %s -> would restart x-ui" % "; ".join(events))
                last_restart = now
            else:
                log("TRIGGER: %s -> restarting x-ui" % "; ".join(events))
                try:
                    r = subprocess.run(["systemctl", "restart", "x-ui"],
                                       timeout=120)
                    log("x-ui restart issued, rc=%s" % r.returncode)
                except Exception as e:
                    # Bounded: a hung systemctl must not wedge the
                    # watcher (and miss every later flip) forever.
                    log("x-ui restart failed/timed out: %r" % e)
                last_restart = time.time()
        time.sleep(POLL)


if __name__ == "__main__":
    main()
