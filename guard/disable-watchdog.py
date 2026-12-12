#!/usr/bin/env python3
"""disable-watchdog: make panel client-disable take effect in real time.

Xray never terminates established connections when a user is disabled or
removed, so a disabled client can keep proxying on its existing tunnels
indefinitely (seen live on RN, 2026-11-03: client 55 kept downloading at
~2.4 MB/s after being disabled in the panel). This watcher polls the 3x-ui
database every 5s; when a client (or a whole inbound) flips from enabled to
disabled, or an enabled client is deleted, it restarts x-ui once, which drops
every Xray tunnel and makes the disable effective immediately.

Guards:
- the snapshot is persisted, so a watcher restart does not miss flips;
- no action while x-ui is intentionally stopped (maintenance windows);
- 60s cooldown between restarts; DB read errors are skipped, never fatal.
Test hooks: WATCHDOG_NORESTART=1 logs instead of restarting; creating
/tmp/watchdog-test-trigger forces one trigger cycle.
"""
import json, os, sqlite3, subprocess, time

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
    try:
        clients, inbounds = {}, {}
        for iid, settings, enable in con.execute("SELECT id, settings, enable FROM inbounds"):
            inbounds[str(iid)] = bool(enable)
            try:
                obj = json.loads(settings or "{}")
            except Exception:
                obj = {}
            for c in obj.get("clients") or []:
                em = c.get("email")
                if em:
                    clients["%s|%s" % (iid, em)] = bool(c.get("enable", True))
        return {"clients": clients, "inbounds": inbounds}
    finally:
        con.close()


def diffs(old, new):
    out = []
    for k, v in (old.get("clients") or {}).items():
        if v and not new["clients"].get(k, False):
            out.append("client %s disabled/removed" % k)
    for k, v in (old.get("inbounds") or {}).items():
        if v and not new["inbounds"].get(k, False):
            out.append("inbound %s disabled/removed" % k)
    return out


def xui_active():
    return subprocess.run(["systemctl", "is-active", "--quiet", "x-ui"]).returncode == 0


def main():
    os.makedirs(os.path.dirname(STATE), exist_ok=True)
    prev = None
    if os.path.exists(STATE):
        try:
            prev = json.load(open(STATE))
        except Exception:
            prev = None
    if prev is None:
        try:
            prev = snapshot()
        except Exception as e:
            log("baseline snapshot failed: %r" % e)
            prev = {"clients": {}, "inbounds": {}}
        log("baseline: %d clients, %d inbounds" % (len(prev["clients"]), len(prev["inbounds"])))
    last_restart = 0.0
    while True:
        try:
            cur = snapshot()
        except Exception:
            time.sleep(POLL)
            continue
        events = diffs(prev, cur)
        if os.path.exists(TRIGGER):
            events = events + ["test trigger file"]
            try:
                os.remove(TRIGGER)
            except OSError:
                pass
        prev = cur
        try:
            json.dump(prev, open(STATE, "w"))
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
                r = subprocess.run(["systemctl", "restart", "x-ui"])
                last_restart = time.time()
                log("x-ui restart issued, rc=%s" % r.returncode)
        time.sleep(POLL)


if __name__ == "__main__":
    main()
