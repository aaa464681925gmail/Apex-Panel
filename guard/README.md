# client-guard 限速守护源码

面板「独立限速 / 超量限速」的执行端。面板本身只写配置，真正的限速、
超量降速、超量断网都由这里的守护进程执行：

- `client-guard.py`：主守护，10 秒轮询面板 DB，经 xray API 给超量
  客户端加路由规则引到 SOCKS 节流出口（tc HTB 限速）；超量触发时
  杀掉该客户端已有的大流量长连接（四条件保守归属，防误伤），逼其
  重连走限速出口。装到 `/usr/local/bin/client-guard.py`。
- `disable-watchdog.py`：禁用看门狗，装到 `/usr/local/bin/`。
- `config.json`：默认配置模板，装到 `/etc/client-guard/config.json`
  （已存在时安装脚本不覆盖）。
- `guard-aux.json`：节流出口 xray 配置模板，打包进 bundle 时改名为 `opt/client-guard/aux.json`（仓库里不能叫 aux.json，aux 是 Windows 保留文件名，会让 Windows CI checkout 失败）
  （已存在时不覆盖，运行时由 client-guard 按档位重写）。
- `systemd/`：三个服务单元 client-guard / client-guard-aux /
  disable-watchdog。

## 打包 guard-bundle.tar.gz

Release 里的 `guard-bundle.tar.gz` 按目标文件系统布局打包：

```
etc/client-guard/config.json
etc/systemd/system/client-guard.service
etc/systemd/system/client-guard-aux.service
etc/systemd/system/disable-watchdog.service
opt/client-guard/aux.json
usr/local/bin/client-guard.py
usr/local/bin/disable-watchdog.py
```

改 guard 源码后必须重新打包 bundle、上传到新 Release，并同步更新
install.sh 里的 GUARD_URL 与 GUARD_SHA256，否则新装机器拿到的还是旧版。
