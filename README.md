# Phoenix

[![Release](https://img.shields.io/github/v/release/Xiuyixx/Phoenix)](https://github.com/Xiuyixx/Phoenix/releases)
[![License](https://img.shields.io/github/license/Xiuyixx/Phoenix)](https://github.com/Xiuyixx/Phoenix/blob/master/LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/Xiuyixx/Phoenix)](https://github.com/Xiuyixx/Phoenix/blob/master/go.mod)

Phoenix 是一个面向 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) 的原生插件，围绕 Codex、Claude 与 Antigravity 订阅凭证提供额度状态、账号错误通知、自动点火、自动重置以及管理页面操作入口。Kimi 与 Grok 在服务列表中标记为不支持，不参与轮询与点火。

当前版本：`0.1.27`。通知支持 Bark、Telegram 与 webhook 三个渠道，Telegram 为 Phoenix 默认提供的渠道；reset credit 自动/手动重置是 Phoenix 相对底本的差异功能。

## 目录

- [快速安装](#快速安装)
- [主要功能](#主要功能)
  - [额度与账号状态](#额度与账号状态)
  - [重置排期与历史](#重置排期与历史)
  - [通知](#通知)
  - [自动点火](#自动点火)
  - [自动重置](#自动重置)
  - [MCP](#mcp)
- [配置说明](#配置说明)
- [安全与运行边界](#安全与运行边界)
- [故障排查](#故障排查)
- [参考与致谢](#参考与致谢)
- [许可证](#许可证)

## 快速安装

Phoenix 使用 CLIProxyAPI v8 插件 SDK（当前依赖 v8.0.36），以 c-shared 动态库加载。

| 平台 | 架构 | 文件 |
| --- | --- | --- |
| Linux | amd64、arm64 | `phoenix.so` |
| Windows | amd64 | `phoenix.dll` |

macOS 可以在具备 Go、CGO 和对应编译工具链的机器上自行构建；构建结果必须使用 CPA 所在系统对应的动态库格式和架构。

### 1. 下载正确的 Release 包

以下步骤适用于已经运行 CLIProxyAPI 的服务器。请先确认 CPA 使用的系统和 CPU 架构：

```bash
uname -s
uname -m
```

架构对应关系：

- `x86_64` → `amd64`。
- `aarch64` 或 `arm64` → `arm64`。

打开 [Phoenix Releases](https://github.com/Xiuyixx/Phoenix/releases)，选择目标版本，例如 `v0.1.27`，下载与 CPA 运行平台匹配的压缩包和对应 `.sha256` 文件。

Linux amd64 示例：

```bash
VERSION=0.1.27
mkdir -p /tmp/phoenix-$VERSION
cd /tmp/phoenix-$VERSION
curl -fL -o phoenix.zip "https://github.com/Xiuyixx/Phoenix/releases/download/v$VERSION/phoenix_${VERSION}_linux_amd64.zip"
curl -fL -o phoenix.zip.sha256 "https://github.com/Xiuyixx/Phoenix/releases/download/v$VERSION/phoenix_${VERSION}_linux_amd64.sha256"
sha256sum -c phoenix.zip.sha256
unzip -l phoenix.zip
unzip -o phoenix.zip
```

校验通过后，压缩包中应至少包含：

- `phoenix.so` 或 `phoenix.dll`。
- `VERSION`。

Windows 使用 PowerShell 校验：

```powershell
$version = "0.1.27"
$file = "phoenix_${version}_windows_amd64.zip"
(Get-FileHash $file -Algorithm SHA256).Hash.ToLower()
Get-Content "${file}.sha256"
```

两边显示的 SHA256 值必须一致。

### 2. 确认 CPA 插件目录

CLIProxyAPI 的默认插件目录通常是 CPA 工作目录下的 `plugins`。如果配置文件显式设置了插件目录，应以配置文件为准。插件目录按运行系统和架构分层：

```text
<plugins-dir>/linux/amd64/phoenix.so
<plugins-dir>/linux/arm64/phoenix.so
<plugins-dir>/windows/amd64/phoenix.dll
<plugins-dir>/darwin/amd64/phoenix.dylib
<plugins-dir>/darwin/arm64/phoenix.dylib
```

当前 Release 只提供前三种资产。不要把 Linux `.so` 放到 Windows 或 macOS 目录，也不要把 `arm64` 文件放到 `amd64` 目录。

如果 CPA 使用的是默认插件目录，可按下面方式安装 Linux amd64：

```bash
CPA_DIR=/path/to/CLIProxyAPI
mkdir -p "$CPA_DIR/plugins/linux/amd64"
install -m 0755 phoenix.so "$CPA_DIR/plugins/linux/amd64/phoenix.so"
```

把 `/path/to/CLIProxyAPI` 替换成真实 CPA 目录。不要直接覆盖正在运行的插件文件；推荐先停止 CPA，替换文件后再启动。

### 3. 启用插件

在 CPA 的 `config.yaml` 中确认插件总开关已开启，并在 `plugins.configs` 下添加 Phoenix 配置：

```yaml
plugins:
  enabled: true
  configs:
    phoenix:
      enabled: true
      ignition:
        enabled: true
        start_hour: 7
        end_hour: 22
        end_grace_minutes: 30
```

建议先使用以下最小配置确认插件能被 CPA 加载：

```yaml
plugins:
  enabled: true
  configs:
    phoenix:
      enabled: true
```

确认加载成功后，再通过管理页面配置通知和自动点火。这样可以把“插件加载问题”和“上游通知/点火问题”分开排查。

### 4. 重启并检查加载结果

修改配置后重启 CPA。不同部署方式的命令不同，例如：

```bash
# Docker Compose
docker compose restart

# systemd，服务名称以实际部署为准
sudo systemctl restart cliproxyapi
```

重启后检查：

- CPA 日志中出现 Phoenix 注册或加载信息。
- 管理中心的插件菜单出现 `Phoenix`。
- 打开 Phoenix 页面后状态显示“运行中”。
- 页面可以读取配置并保存设置。
- 使用“测试推送”确认已配置的通知渠道能收到消息。

不要直接假设服务名称、配置路径或容器名称。先用实际部署中的 `systemctl list-units`、`docker compose ps` 和 CPA 启动参数确认。

从源码构建、本地打包与版本发布流程见 [docs/development.md](docs/development.md)。

## 主要功能

### 额度与账号状态

Phoenix 通过主动轮询（默认每 300 秒）与被动接收 CPA 的 usage 回调两条路径收集额度数据，覆盖 5 小时与 7 天两个窗口。没有收到有效额度数据时，页面显示等待状态，不会把缺失数据当成 100% 或 0% 使用量。

额度采样会持久化到插件数据目录下的历史文件（默认保留 40 天），管理页面用“额度变化”图表展示：总览按采样点着色（满/高/中/低/空五档，与额度条同色），可点开单账号详情曲线（含匀速参考线、预测线与重置标记），支持 5 小时 / 7 天窗口与时间范围切换。缺数据的时段按已有读数和重置时间估算（跨重置回满），估算段在详情图为半透明实线、在概览条带中更淡，悬停标注“（估算）”；匀速参考线、速率与样本数只用真实样本。账号读不到或登录失效时卡片留在原组显示原因，不计入合计，恢复读到后自动恢复；Antigravity 额度查询被权限拒绝时提示简化为“额度查询被拒绝，不代表无法聊天”，未打码时悬停可看错误原文。额度卡底部标注读数来源（主动查询 / 被动读取）与读取时间。

设置页的“账号”区支持拖动排序、填写名称与权重，卡片与图表的顺序跟随账号顺序；名称取自 CPA 凭证备注的第一行。

各服务的额度请求地址、窗口识别与被动数据规则见 [架构文档](docs/architecture.md#额度获取)。

### 重置排期与历史

额度页在“额度变化”图表和事件列表之间有“重置”卡片，对照 [Did Codex Reset](https://didcodexreset.com/zh.html) 与 [Agy Reset](https://agyreset.com/zh) 的预告、公告、重置时间与账号首次测到提前恢复的时间：待重置排期置顶，可按来源（全部 / Codex / Antigravity）筛选，默认显示最近 5 条历史，可继续翻页；详情显示来源原文和链接。实测取自本地额度历史，最多回看 40 天。时间按页面时区显示，区分准确时刻、整段窗口和截止时间，窗口到期不自动判定为重置完成。相近的记录可能来自不同原因，单个账号回满不代表全局重置。

查看排期和历史不要求开启通知转发：打开额度页时，即使两个转发开关都关闭，插件也会向两个站点查询记录，不发送账号信息；各站点独立缓存 5 分钟，页面查询每站每小时最多 36 次。浏览不开启推送，也不改变转发的去重状态。

### 通知

通知按 Bark → Telegram → webhook 的顺序扇出，同时发送到所有已配置的渠道（可按渠道选择接收范围与类型，见下）；三个渠道都没配时推送关闭。当前通知场景包括：

- 账号返回 `401` 或 `403`，通常表示凭证失效、账号未授权或账号被停用。
- 账号返回 `429`，通常表示限流或额度耗尽。
- 额度降到提醒阈值（默认剩余 20% / 10% / 5% 各通知一次），额度恢复、重置前提醒。
- 自动重置成功。
- 点火失败或熔断。
- 测试推送。

通知文案为 Phoenix 定稿：中文通知用单个表情标题（🟢 Normal / 🟡 Warning / 🔴 Exhausted）与账号 / 模型 / 5H / 7D / 状态 / 时间逐行字段，账号用邮箱标识；英文通知保持 Lamplighter 原文案。

设置 Telegram Bot Token 和接收 ID 后，Phoenix 可以向一个或多个接收者发送提醒。多个接收 ID 使用英文分号分隔，例如：

```text
123456789;987654321;-1001234567890
```

Bot Token 只用于调用 Telegram Bot API，不写入 Git 仓库。管理接口返回的配置中 Bot Token 一律脱敏（只返回是否已设置），页面留空表示不修改。Bot Token 为空时该渠道不启用；Token 已填但未填接收 ID 时，设置页会报“Telegram 设置无效”，通知横幅中显示原因。

Bark 填推送地址（到 device key 为止），webhook 支持自定义方法、请求头、请求体与成功条件。Did Codex Reset 与 Agy Reset 信号默认关闭；开启后分别按 `codex_reset_updates.poll_seconds`、`agy_reset_updates.poll_seconds`（默认 300 秒）轮询 https://didcodexreset.com/openapi/v1/records 与 https://agyreset.com/openapi/v1/records，两者的开关、查询时间和去重状态各自独立，同时到点时并行读取。去重后经已配置的通知渠道（含 Telegram）转发，Agy Reset 通知写明重置的模型，点开跳到 agyreset.com 的对应记录，webhook 的 `kind` 为 `agy_reset`；发送失败的一边（推送或 MCP 收件箱）留待下轮只重试失败的一边，成功的一边不重复。

设置页“通知渠道”可按渠道选择接收范围与类型（`notification_channels`）：Telegram、Bark、webhook、MCP 四个渠道各选单账号（`account`）/多账号合计（`total`）与通知类型（提醒、偏低、告急、耗尽、额度恢复、重置前提醒、站点重置排期、站点重置完成）；站点重置信号不受范围限制。默认推送渠道为单账号全部类型，与此前行为一致；合计通知只发给主动选了 `total` 的渠道，按同服务、同额度组、同窗口多账号权重加权判断，任一账号读不到时合计暂停。耗尽通知附带预计恢复：合计按各账号的权重与重置时间列出阶梯百分比（先恢复一部分、再到 100%），5 小时与 7 天同时耗尽时按较晚的重置算，恢复时间未知时注明、只列已知部分；估算假设期间没有新用量，不含付费额外用量。凭证异常、套餐变化、点火暂停等其他通知仍发已配置的推送渠道，不进 MCP。

各渠道的发送格式与成功条件见 [架构文档](docs/architecture.md#通知)。

### 自动点火

点火通过宿主的模型执行回调发送一次最小请求（只要求回复 `OK`，不推理、不用工具），从而开始一个新的 5 小时窗口；点火后会多次复查，确认出现固定的未来 5 小时重置才算成功，否则报未确认并按退避重试，多次失败后熔断。自动点火有两种方式（`ignition.mode`，设置页“自动点火”区可选）：默认 `reset`（按重置时间）在每日开始—结束（加宽限分钟）时段内按 5 小时窗口的重置时间调度，默认 7–22 点、结束后宽限 30 分钟；`timetable`（固定时刻表）由开始时刻起每 5 小时一个时刻、不超过结束时刻（结束不晚于开始时指第二天），默认每天 07:00、12:00、17:00、22:00 各点一次，不管窗口是否在计时，错过 10 分钟不补点，失败暂停到下一个时刻，时刻表模式不使用结束后宽限；5 小时额度已用完时，重置之前的时刻跳过，不发请求也不推送通知，点火表显示“5 小时额度已用完”和重置时间。两种方式的失败重试间隔默认 300 秒、熔断前瞬时失败上限默认 3 次，时刻按插件时区（`timezone`，未设置时跟随 CPA 服务器）计算。

点火模型按服务区分：Codex 最新 Luna 优先、Claude 最新 Haiku 优先、Antigravity Gemini 组最新 Flash 优先；Antigravity 自动点火默认关闭，开启后默认只点 Gemini 组。管理页面的“立即操作”卡片是一张点火目标表，每行对应一个额度组。Codex 行有两个独立按钮，顺序固定为“立即重置”在前、“立即点火”在后；其他服务行只有“立即点火”。立即重置只走重置流程，立即点火只走点火流程，两者互不触发。

点火模型按插件当前配置显示；设置了模型列表 API key 后，插件会从 CPA 的 `/v1/models` 读取候选模型，但已配置的模型始终优先。已配模型被拒时按列表候选 fallback。模型列表 API key 的校验走插件路由 `POST /check-models-key`（插件直连 CPA），页面不直接请求 CPA 的 `/v1/models`。

**Antigravity 全局重置后清冷却并点火**（`ignition.agy_reset`，默认关闭，旧配置无此键时也是关）：同时开启自动点火、Antigravity 监控与点火并勾选相应额度组后，插件按 `agy_reset_updates.poll_seconds` 读取 Agy Reset 公告，无需开启转发或配置通知渠道；不开则不为它发任何请求。首次成功读取只记录起点，不补处理已有公告；查询间隔达到或超过一小时可能错过公告。只处理一小时内、置信度至少 90% 的全局重置完成公告：对仍被 CPA 按旧重置时间冷却（还剩 10 分钟以上）、且公告范围内的额度组在最近 15 分钟的读数中没有窗口用完的 Antigravity 账号，自动清除 CPA 冷却（按账号，不分模型）并在点火时段外点火一次；指定了点火模型时只处理该模型。公告本身不证明额度已恢复，读数过期、仍有窗口用完或查不到读数时不清冷却。同一公告只处理一次并先写入状态文件，重启不重发；清冷却或点火失败不为该公告重试，也不计入点火的重试与熔断（凭证失效、账号停用仍暂停点火）。点火成功只说明模型可用，不确认剩余额度；这次点火可能开启新窗口或在时刻表外消耗少量额度。开启期间 Agy Reset 的后台读取不跟随重定向，返回重定向时本次既不触发也不转发。转发开关 `agy_reset_updates.enabled` 默认关闭不变，与此开关独立。

点火时间、请求、确认与失败保护的细节见 [架构文档](docs/architecture.md#点火)。

### 自动重置

自动重置只针对 Codex 订阅渠道的周用量窗口：被动 usage 回调收到 `usage_limit_reached` 的 429、周窗口耗尽且账号持有可用 reset credit 时，自动消耗一张最早到期的 credit 并清除 CPA 本地冷却，无需人工干预；点火开关开启时，在点火宽限后自动点火一次。

同一凭证 5 分钟内只做一次重置决策，消费 credit 只发一次；清除冷却失败时通知“重置未完全成功”，不重复消费 credit。网络错误、凭证缺失、没有可用 credit 或上游返回其他结果时，不会伪造成功状态。

手动重置（“立即重置”按钮或 `POST /v0/management/phoenix/reset`）只走重置流程，不自动点火；自动重置成功后仍会按配置的延迟自动点火一次。

触发条件与重置链的完整流程见 [架构文档](docs/architecture.md#重置)。

### MCP

独立 MCP HTTP 服务默认关闭。开启后在 `mcp_listen`（默认 `127.0.0.1:8318`）监听，密钥为空时页面在同一次保存中生成 `phxmcp_` 前缀的随机密钥。客户端配置示例：

```bash
claude mcp add --transport http phoenix http://127.0.0.1:8318/mcp --header "Authorization: Bearer <key>"
```

开启 MCP 通知（`notification_channels.mcp.enabled`，默认关闭，与 MCP 服务开关 `mcp_enabled` 相互独立）后，所选范围/类型的通知存入收件箱（最多 1000 条、30 天，关闭即清空），客户端可用 `get_notifications` 工具按游标读取（首次 `after: "latest"` 只取游标）；读取仍需开启 MCP 服务。推送与 MCP 分别记录投递进度，只重试失败的一边。

协议、鉴权与工具数据见 [架构文档](docs/architecture.md#mcp)。

## 配置说明

| 配置 | 作用 |
| --- | --- |
| `enabled` | Phoenix 总开关。关闭后插件保留注册能力，但不执行主动功能。 |
| `bark_url` / `bark_group` / `bark_icon` | Bark 推送地址（到 device key 为止）、通知分组（默认 `CPA`）、通知图标（默认空）。`bark_icon_ok` / `bark_icon_warning` / `bark_icon_critical` 按标题的 🟢/🟡/🔴 三色状态标记分别选图标，留空时用 `bark_icon`。 |
| `webhook` | 自定义 webhook：`url`、`method`、`headers`、`body`、`success_json`；`url` 为空时不启用。 |
| `notice_threshold` / `low_threshold` / `critical_threshold` | 提醒阈值（剩余百分比），默认 `20` / `10` / `5`，须从高到低。旧配置的 `alerts.thresholds` 数组仅在三个新阈值均未写时映射。 |
| `telegram` | Telegram 推送：`bot_token`、`chat_ids`（多个用分号分隔）、`enabled`；`bot_token` 为空时不启用。 |
| `reset` | reset credit 重置：`enabled`（默认开启）、`credentials`（凭证序号列表或逗号分隔文本，留空为全部 Codex 凭证）、`weekly_only`（默认仅每周窗口）、`minimum_reset_seconds`（默认 `86400`）。 |
| `recovery_notify` | 额度恢复通知模式，分 5 小时 / 7 天窗口：`off` / `all` / `after_exhausted`；默认 5 小时 `after_exhausted`、7 天 `all`。 |
| `reset_reminder` | 重置前提醒模式，分 5 小时 / 7 天窗口：`off` / `all` / `has_remaining`；默认 5 小时 `off`、7 天 `has_remaining`。`has_remaining` 只在提醒时剩余高于 `critical_threshold` 才提醒。 |
| `reset_reminder_hours` | 重置前提醒提前多少小时，分 5 小时 / 7 天窗口，每类最多 3 个、每个提前时间每个周期提醒一次；默认 5 小时 `[1]`、7 天 `[24]`。5 小时窗口取 0.5～4.5，7 天窗口取 1～167，可为小数；超出范围的值按最近的边界处理，重复的值合并，多于 3 个时取最大的 3 个，空数组恢复默认值。一次读数越过多个提前时间时只发一条；第一次看到窗口时不发提醒。设置页“提醒规则”的“提前（小时）”一行按窗口填写，多个值用逗号分隔，如 `24, 10`；不想提醒请把模式选为“关闭”。 |
| `poll_interval_seconds` | 主动额度查询间隔（秒），默认 `300`，最小 `60`。 |
| `request_timeout_seconds` | 上游请求超时（秒），默认 `20`。 |
| `passive_skip_seconds` / `passive_skip_max_minutes` | 整点前有被动数据时跳过主动查询的秒数（默认 `60`）与同一账号最多连续跳过分钟数（默认 `30`）。 |
| `cpa_base_url` | CPA 地址，用于读取模型列表，默认 `http://127.0.0.1:8317`，请按 CPA 实际监听地址填写。 |
| `models_api_key` | 从 CPA 读取模型列表用的 API key（请用专用 key，不要填管理密钥）。 |
| `notification_channels` | 按渠道选择通知范围与类型：`telegram` / `bark` / `webhook` / `mcp` 各有 `scopes`（`account` / `total`）与 `types`（8 种），`mcp` 另有 `enabled`（默认关闭）。缺失字段用默认（推送单账号全部类型；MCP 合计 + 告急/耗尽/恢复/站点重置完成），空数组表示不接收，未知值拒绝应用。 |
| `mcp_enabled` / `mcp_listen` / `mcp_key` | 独立 MCP 服务开关、监听地址（默认 `127.0.0.1:8318`）、Bearer 密钥（`phxmcp_` 前缀）。 |
| `ignition.enabled` | 自动点火开关，默认开启。 |
| `ignition.mode` | 自动点火方式：`reset`（按重置时间，默认，旧配置无此键时也是它）或 `timetable`（固定时刻表）。 |
| `ignition.agy_reset` | Antigravity 全局重置后清冷却并点火，默认关闭，旧配置无此键时也是关；显式写 `false` 可关。开启后按 `agy_reset_updates.poll_seconds` 读 Agy Reset 公告（不需转发），对新鲜读数证明额度已恢复但仍被 CPA 旧冷却的账号清冷却并点火一次。 |
| `ignition.model` | 旧配置写法，等价于 `providers.codex.model`；仅当后者未写时映射，已配值优先（用户已配的 `gpt-6-luna` 不会丢失）。 |
| `ignition.start_hour` / `ignition.end_hour` | 自动点火每日开始 / 结束小时，默认 `7` / `22`。时刻表模式下是第一个时刻 / 最后一个时刻不晚于的小时，结束不晚于开始时指第二天。 |
| `ignition.end_grace_minutes` | 每日结束后的宽限分钟，默认 `30`；只用于按重置时间模式。 |
| `ignition.grace_seconds` | 额度窗口重置后等待的秒数，默认 `3`；时刻表模式下请求在时刻之后延迟这么多秒发出，窗口在时刻后 9 分钟内重置时在重置之后延迟。 |
| `ignition.failure_retry_seconds` | 点火瞬时失败后的重试间隔（秒），默认 `300`，最长 `86400`（一天）；`ignition.post_success_hold_seconds`（点火成功后的保持秒数）同样最长一天。 |
| `ignition.max_transient_failures` | 点火熔断前的瞬时失败上限，默认 `3`。 |
| `providers.<服务>.monitor` / `.ignite` / `.model` / `.groups` | 每服务的监控开关、自动点火开关、点火模型与点火额度组。Codex 与 Claude 默认点火开启，Antigravity 默认关闭、开启后默认只点 `Gemini` 组；Kimi 与 Grok 不点火。 |
| `codex_reset_updates` / `agy_reset_updates` | Did Codex Reset / Agy Reset 转发：`enabled`（默认关闭）、`poll_seconds`（默认 `300`）、`notify_current_pending`。开关只控制后台转发，不控制 `ignition.agy_reset`（两者独立、共用 `poll_seconds`）；打开额度页时，即使两个开关都关闭，插件也会向两个站点查询重置排期和历史记录。 |
| `history_retention_days` | 额度历史保留天数，默认 `40`。 |
| `data_dir` | 状态和历史目录，默认插件目录下的 `data/phoenix`。 |
| `account_weights` / `account_order` | 账号权重与账号顺序（设置页拖动排序后保存）。 |
| `hidden_groups` | 页面不显示的额度组，格式为 `服务|额度组名`，如 `kimi|Kimi`；设置页“服务”区的“显示的额度组”可勾选。隐藏后概览与图表不显示该组，监控、点火与通知不受影响。 |

设置页面可以修改通知、提醒规则、点火与高级字段。保存时页面调用 CPA 的 v8 管理接口 `PATCH /v8/management/config/plugins/configs/phoenix`（深合并；清除字段时保存后显式 DELETE 对应路径），每次带一个随机 `config_token`；CPA 合并后写入 `config.yaml` 并重新下发给插件，页面等到自己的 token 被回显才显示“已生效”，重启后配置仍然有效。管理接口返回的模型列表 API key 与 MCP 密钥一律脱敏，页面留空表示不修改。

## 安全与运行边界

- 不要把 Bot Token、access token、完整凭证 JSON 或 CPA 管理密钥提交到 Git。
- 插件连接的外部地址包括 `didcodexreset.com` 和 `agyreset.com`（打开额度页查看重置排期与历史，或开启相应站点的通知转发时），请求不带账号信息。
- 自动重置会消耗真实 reset credit。建议先使用测试账号，并保持 `weekly_only: true`。
- reset credit 接口是上游非官方接口，接口字段或策略变化可能导致流程失败，需要根据 CPA 日志处理。
- 点火会发送真实模型请求并开始新的 5 小时窗口，首次部署建议先把 `ignition.enabled` 设为 `false`，确认额度、被动数据、页面和通知正常后再开启。
- 卸载或升级前应停止 CPA，替换对应平台的插件文件，再启动并观察日志。

## 故障排查

### 管理中心没有 Phoenix

按顺序检查：

1. 插件文件扩展名是否与 CPA 平台一致。
2. 文件是否放在 `<plugins-dir>/<goos>/<goarch>/` 目录。
3. CPA 是否设置了 `plugins.enabled: true`。
4. 配置键是否为 `plugins.configs.phoenix`。
5. 当前 CPA 版本是否支持 v8 插件 ABI。
6. CPA 启动日志中是否有动态库加载错误。

### 页面显示运行中但没有账号数据

这通常表示插件已加载，但 CPA 尚未产生可识别的 usage 记录，或上游响应没有可解析的额度字段。先通过 CPA 发起一次对应服务的请求，再查看 Phoenix 页面和 CPA 日志。

### 设置保存后没有生效

页面保存后会等 CPA 回显 `config_token` 才显示“已生效”。如果一直显示“未能验证”，检查 CPA 是否为 8.1.20 或更新（v8 管理接口自该版可用），以及 `config.yaml` 是否可写。

### 没有收到通知

检查 Bark 地址、Telegram Bot Token 与接收 ID、webhook 地址与 `success_json` 是否正确、服务器是否可以访问通知服务。先点击“测试推送”，再检查 CPA 日志中的 HTTP 错误。测试推送按渠道分别回显结果；Telegram 通道失败时页面横幅会显示原因。

### GitHub Release 构建失败

先打开对应 Actions 运行记录。当前工作流中：

- Linux 使用 Bash、`zip` 和 `sha256sum`。
- Windows 使用 PowerShell、`Compress-Archive` 和 `Get-FileHash`。
- Linux amd64、Linux arm64、Windows amd64 成功后才会创建 Release。

构建警告不会自动等同于失败，应以每个 job 的 `conclusion` 和最终 Release 资产为准。

## 参考与致谢

Phoenix 0.1.0 从 [PosvdM/cpa-plugin-lamplighter](https://github.com/PosvdM/cpa-plugin-lamplighter) 干净复刻而来，并系统改名为 Phoenix：额度管理页面、额度卡片、历史展示、自动点火概念、通知组织方式和 CLIProxyAPI 原生插件结构均以该项目为底本。reset credit 流程参考了 [mrchi/cpa-plugin-codex-auto-reset](https://github.com/mrchi/cpa-plugin-codex-auto-reset) 与 [JefferyZhang2019/cpa-plugin-codex-auto-reset](https://github.com/JefferyZhang2019/cpa-plugin-codex-auto-reset)（周用量窗口判定、credit 查询/消费、`host.routing.reset_cooldown` 回调思路）。感谢 Lamplighter 作者以及 CLIProxyAPI 社区提供的开源实现和经验。Phoenix 与 Lamplighter 互相独立，具体许可证、版权和第三方代码归属以各项目仓库为准。

## 许可证

本项目按 GNU AGPLv3 授权，见 `LICENSE`。使用或再分发 Phoenix 前，请同时遵守 CLIProxyAPI 以及所使用第三方依赖的许可证要求。
