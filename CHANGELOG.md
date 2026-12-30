# Changelog

## 0.1.22 - 2026-12-30

借鉴 Magpie 版 Lamplighter v0.1.26（未发布，PR #45）的修复，逐项核对 Phoenix 现行行为后只借真正缺的，适配到 CPA 宿主：

- 通知错误不再回显响应正文：Bark 失败只报 HTTP 状态码/code 与已知原因（缺少/无效设备密钥、APNs 拒绝等），正文可能含设备密钥，不再拼进错误；Telegram 只显示经脱敏的 Bot API description，非 JSON 响应只报状态码；webhook 响应脱敏补齐非 JSON body 不回显、JSON 数字密钥与转义形式替换、长 token 串整段去掉；传输错误剥离带密钥的 URL 与畸形响应引用。脱敏新增 JSON 文本逐字符串处理。
- Claude 重置时间分钟取整不再重复告警：阈值告警的同周期判断与重置提醒统一用 2 分钟容差。
- Antigravity 点火选模型检查额度组：自动候选按额度组过滤，配置模型属于另一额度组时报错不发请求；上游只提示 `disabled in this account` 时按模型被拒换下一个候选、不暂停账号，有明确停用证据才暂停整个账号。
- 凭证查询连续失败按登录指纹分开计，换登录清零重计；后台循环异常退出立即撤销就绪状态，等待中的命令不再在重启后执行；状态快照的下次点火/阻塞窗口按当前窗口现算，不拼新窗口加旧时间。
- 资源与状态卫生：代理连接池上限 32（LRU 淘汰）；相同读数不再无条件重写状态文件；账号连续缺席 40 天才清理其状态（在场判定用 CPA 原始凭证列表，禁用/未监控仍算在场）。
- MCP：`list_quotas` 给 Antigravity 停用账号加停用说明；历史样本截止到状态观测时间；批处理总时限 185 秒，超时未运行的调用逐条应答。
- 历史：区间内无样本但区间前 24 小时内有样本的窗口单独给一条 lead 系列；已退役窗口按 ID 判类型与标签；超长行扫描可取消。

## 0.1.21 - 2026-12-29

借鉴 Magpie 版 Lamplighter v0.1.23 与 v0.1.24 的更新，适配到 CPA 宿主：

- 新增 Agy Reset 转发：`agy_reset_updates` 设置与设置页开关，默认关闭；开关、查询时间与去重状态与 Did Codex Reset 各自独立，同时到点时并行读取。通知写明重置的模型（全部模型、第三方模型、Gemini 或命名模型，未知时不写），点开跳到 agyreset.com 对应记录；Bark、Telegram 与 webhook 三个渠道都支持，webhook 的 kind 为 `agy_reset`。旧状态文件没有该字段时照常加载。
- 重置信号小修：套餐未知时通知不再显示“范围：unknown”（全部未知时整行不显示）；排期更新去重只比较时间和置信度，套餐或模型写法、顺序不同不再重复推送，旧状态里已推送的排期也不重发。
- 时刻表模式下 5 小时额度用完时跳过重置之前的点火时刻：重置加 `grace_seconds` 晚于时刻之后 9 分钟时不发请求、不计失败、不推送，发送前再检查一次；手动点火不受影响。点火表显示“5 小时额度已用完”和重置时间，下次点火为重置之后的时刻；重置落在时刻容差内时，跳过的时刻在重置后不提前重新打开。默认重置模式行为不变。

## 0.1.20 - 2026-12-21

借鉴 Magpie 版 Lamplighter（PosvdM/magpie-lamplighter）截至 v0.1.22 的更新，逐项移植到 CPA 宿主：

- 重置前提醒支持多个提前时间：新增 `reset_reminder_hours`，5 小时窗口与 7 天窗口各最多 3 个（0.5–4.5 小时 / 1–167 小时，默认 `[1]` / `[24]`），设置页可填（逗号/中文逗号/空格分隔，严格校验）；一次读数越过多个提前点只发一条；旧状态的已发记录迁移不重发。重置提醒同周期去重容差改为 2 分钟，修复被动数据截到分钟与主动查询差 59 秒时的重复提醒；其他同周期判断仍为 10 秒。
- 点火可选固定时刻表模式：`ignition.mode: timetable` 时每天按 `start_hour` 起每 5 小时一个时刻（默认 07:00、12:00、17:00、22:00）点火，不管窗口是否在计时，错过 10 分钟不补点，失败暂停到下一时刻，成功一次即结束且重启不重复；默认 `reset` 模式行为不变。自动重置后的点火与手动操作仍走原流程。
- 图表缺数据估算扩展到单账号行与展开行：断档补估算点、跨重置回满，估算段用半透明实线加图例，悬停标注“（估算）”，速率与匀速参考线只用真实样本。
- 可以隐藏服务的额度组：新增 `hidden_groups` 配置与设置页“显示的额度组”勾选，隐藏后卡片、概览与图表不显示且不计入合计；退役的空额度组不在卡片显示，页面历史不再返回引擎已不认识的额度组样本。
- 读不到的账号留在组里：额度读取失败或登录失效的账号卡片显示“读不到/登录失效”与原因，不计入合计，恢复读到后自动恢复，不再从页面消失。
- 额度卡底部统一标注读数来源（主动/被动）与读取时间。
- Bark 图标三色：新增 `bark_icon_ok` / `bark_icon_warning` / `bark_icon_critical`，按通知标题的 🟢/🟡/🔴 标记选图标，留空回退 `bark_icon`；设置页可填。概览色带与额度条共用同一组档位颜色。
- 全面审查修复（对照 Magpie 版 2026-12-16 审查清单逐项排查，11 项在 Phoenix 均存在）：`state.json` 读不出时不覆盖原文件、损坏时改名留底再重建、保存用随机临时名并落盘后改名；新周期首个低读数不再被上一周期已通知等级吞掉；点火成功按请求发送时间记录；读不到模型列表不当作凭证问题或限流；点火错误有状态码时只按状态码分类，保持期与重试取较晚结束；MCP 按状态/错误代码判断失效与限流，不再子串匹配 401/429；通知与 webhook 错误脱敏（webhook 地址中的用户名/密码、带引号凭证整串），申诉链接按白名单过滤；读数与配置拒绝 NaN、无穷大与越界时间，点火重试/保持最长一天；历史扫描跳过超过 1 MiB 的行；webhook `success_json` 含 null 时响应为 null 或缺字段算失败；重启后事件不重复且不超过 200 条。
- CI 增加 `go test -race ./internal/...`。

## 0.1.19 - 2026-12-15

- 管理页面改用 CPA 的 v8 管理接口：设置读写走 `/v8/management/config/plugins/configs/phoenix`，账号改名走 `/v8/management/credentials/fields`。CPA 内置的 `/v0/management` 接口将在 2027-01-01 退役，插件自己的接口不受影响。v8 配置写入是深合并、null 不删除字段，所以清除权重、webhook 请求头/成功条件和旧字段改为保存后显式 DELETE 对应路径；权重设置只合并单个账号的 key。需要 CPA 8.1.20 或更新版本（v8 接口自该版起可用）。

## 0.1.18 - 2026-12-11

- 上游过载不再计入点火失败：OpenAI 返回 server_is_overloaded（502）或 CPA 因上游过载把凭证置于本地冷却（auth_unavailable）时，点火改为每 5 分钟重试一次，不计入连续失败、不触发 1 小时熔断，过载恢复后立即成功；之前是连续 3 次失败就熔断暂停 1 小时，过载期间反复发暂停通知。

## 0.1.17 - 2026-11-28

- 凭证被上游吊销时立即通知：额度查询第一次报 token_revoked / invalid_grant 就发通知，不再等 30 分钟加 3 次失败；只是 access token 过期、等 CPA 刷新就能恢复的 401 仍按原样等 30 分钟，避免误报。

## 0.1.16 - 2026-11-27

- 点火在窗口到期前失败、重试还没触发窗口就翻篇时，待重试不再随旧窗口一起清除：翻篇后补一次重试，熔断暂停仍按原样清除。

## 0.1.15 - 2026-11-26

- 修复后台循环空转导致 CPU 跑满的问题：自动检查新版本默认关闭，但唤醒时间仍按它计算，一个过期时间点让循环每次都不休眠、一直空转；现在只有开启自动检查时才按它唤醒。

## 0.1.14 - 2026-11-25

- 402 deactivated_workspace 现在判为账号停用，额度查询或点火遇到时立即通知；额度数据超过 30 分钟没刷新也发一次过期提醒，每轮只提醒一次。

## 0.1.13 - 2026-11-25

- 临时错误攒满 3 次触发的熔断最多暂停 1 小时，不再停到次日零点；硬错误仍停到次日零点。

## 0.1.12 - 2026-11-24

- 通知正文每行冒号后都加一个空格，和账号行统一，冒号和内容不再错位。
- 通知标题现在加粗显示。

## 0.1.11 - 2026-11-24

- 通知里的 5H、7D 两行现在和账号、模型、状态、时间对齐：额度行的标签改用全角字符 ５Ｈ、７Ｄ，和两个汉字的标签一样宽，冒号和内容不再错位。
- 通知里的邮箱不再和“账号：”连成一个蓝色链接：邮箱实体改成带 mailto: 地址的链接，账号行在冒号后加一个空格，即使客户端不认实体、自己识别链接，也只会把邮箱本身染蓝。

## 0.1.10 - 2026-11-24

- 点火失败的原因不再直接铺在状态列里：0.1.9 把完整报错文字放在状态栏下方，几行同时失败时表格全是长报错；现在状态栏只显示“上次点火失败”/“失败 N 次”/“暂停至 …”这样的简短状态，完整原因改放悬停提示里，遮住账号名时不显示带账号名的提示。手动点火失败仍会记下来（0.1.9 的后端记录不变）。

## 0.1.9 - 2026-11-24

- 手动点火失败现在会记下来：之前手动点“立即点火”失败后，面板上没有任何痕迹（状态仍显示正常），事后查不到失败原因；现在失败原因记入 last_error，面板状态栏显示“上次点火失败”并把原因放在悬停提示里，自动重试、熔断与凭证状态不受影响。

## 0.1.8 - 2026-11-24

- 立即操作表里“立即重置”与“立即点火”两个按钮之间加 8px 间距：之前两个按钮之间没有任何间隔，贴在一起容易点错。

## 0.1.7 - 2026-11-24

- 无名账号的默认备注改成完整邮箱：之前取邮箱 @ 前最后两个字符，两个账号都叫 xiuyixx 时都显示 `GPT#xx`，分不出来；现在同一服务有多个账号时直接显示 `GPT#xiuyixx@icloud.com` 这样的完整邮箱。填了名称的账号不受影响；没有邮箱时仍用序号兜底；MCP 输出仍按原有规则打码，不返回完整邮箱。

## 0.1.6 - 2026-11-24

- 手动“立即重置”按钮加确认：重置会消耗一张真实 reset credit，误触不可撤销；现在点之前先确认，与点火按钮一致（新增 `reset_confirm` 中英文词条）。
- 设置页“通知已关闭”提示计入 Bark：之前只看 Telegram 与 Webhook，只配 Bark 的用户会看到错误的关闭提示；提示文案与无用词条 `notify_off_telegram` 一并清理。
- Telegram 发送增加 `ok` 字段校验：HTTP 200 但 `ok:false` 时不再当作发送成功，错误里带上 Bot API 返回的 description。
- 页面测试的 I18N 键唯一性检查改为剥离字符串字面量后全量扫描，之前只覆盖约一半的键，多键行的重复测不到；补停用通知空值/单值断言与 Did Codex Reset 错误路径测试（畸形 JSON、网络错误、null 项、page/pageSize）。
- 文档修正：`docs/architecture.md` 的新版本检查段落之前写后台循环每 6 小时读、页面打开时调用，实际自动检查默认关闭、只有手动 `POST /check-update` 触发；`reset_min_interval` 标签改为“重置要求的最短剩余时间”；英文测试推送文案统一为 Telegram。

## 0.1.5 - 2026-11-24

- 修复面板倒计时归零文案：I18N 里 `reset_now` 键重复，倒计时归零时显示的是“立即重置”；重置按钮改用新键 `reset_action`，倒计时归零恢复显示“已重置”/“reset”，与 Lamplighter 一致；页面测试新增 I18N 键唯一性断言。
- 中文账号停用通知恢复错误码与状态：状态行后追加 `（403 · TOS_VIOLATION）` 形式的信息，与 Lamplighter 一致；英文文案与事件 Detail 本就包含该信息。
- Did Codex Reset 拉取地址改为包级变量，新增 httptest 端到端测试覆盖拉取与解析（成功、非 200、异常 payload）。
- README 与开发文档里的版本号更新到 0.1.5；修正一处从 Lamplighter 抄来的注释版本号。

## 0.1.4 - 2026-11-24

- 新增仓库根目录 `registry.json`，为上架 CLIProxyAPI 官方插件商店做准备：schema_version 1，github-release 安装方式，含英文描述、作者、仓库、许可证与 zh-CN 本地化描述。
- 发布工作流在 release job 里生成 `checksums.txt`（三个平台 zip 的 sha256sum 格式，裸文件名），随 release 资产一起发布；商店安装时 CPA 按 `checksums.txt` 校验 zip，之前只有每平台一个 `.sha256` 文件，商店安装会失败。

## 0.1.3 - 2026-11-24

- README 优化：版本号全部更新到 0.1.3；结构改为简介 → 快速安装 → 主要功能 → 配置说明 → 安全与运行边界 → 故障排查 → 参考与致谢 → 许可证；轮询协议、点火调度、重置流程等技术细节只留摘要并指向 docs/architecture.md，不再与 docs 重复；版本与发布流程移到 docs/development.md；顶部增加 Release / License / Go 徽章与目录。

## 0.1.2 - 2026-11-24

- 通知标题改回单个表情：中文 Phoenix 样式通知标题前面的三组表情全部改为一个（例如“🟢 🟢 🟢 GPT 额度状态通知”→“🟢 GPT 额度状态通知”），标题其余文字、标点、空格不变；英文文案不动。

## 0.1.1 - 2026-11-23

- 修复 Telegram 通知里邮箱链接范围过大：发送时对每个邮箱地址加显式 "email" 实体（offset/length 按 UTF-16 码元算），只有邮箱本身可点击，"账号："前缀不再被客户端的自动识别拉进链接；没有邮箱的消息不发 entities 字段。Bark/Webhook 的发送路径与消息正文不动。
- Phoenix 风格通知的标题与模型行改用不带账号后缀的干净标签：额度状态、重置提醒、冷却提醒、账号异常/停用/限流、点火熔断的中文标题与模型行里，标签一律用服务本身的标题（"GPT"、"Gemini"、"Claude / GPT"），不再用带 "#名字"/"#邮箱" 后缀的组标签；账号识别只保留在"账号："行。英文文案不动。

## 0.1.0 - 2026-11-23

- 0.1.0：从 Lamplighter 干净复刻，命名全面清理。
- 模块与插件 id 改为 `github.com/Xiuyixx/Phoenix` / `phoenix`，插件注册元数据（名称 Phoenix、作者 Xiuyixx、仓库 https://github.com/Xiuyixx/Phoenix）与 release 检查地址同步改为 Xiuyixx/Phoenix；SDK 升到 CLIProxyAPI/v8 v8.0.36。
- 版本变量改为 `pluginVersion`，由 `-X main.pluginVersion=...` 注入，默认值、`VERSION` 文件与本 CHANGELOG 三处同步校验（`make check-version`）。
- MCP 密钥前缀由 `llmcp_` 改为 `phxmcp_`；存储键（localStorage / sessionStorage）、插件数据目录（`plugins/data/phoenix`）、配置键与页面文案中的旧名称一并改为 Phoenix。
- 去掉 logo：页眉 logo 图片与相关 CSS、页面 JS 的 logo 镜像回退逻辑已删除，`assets/logo.png` 已删除；Bark 默认图标为空，不再指向旧 logo 地址。
- 构建与发布脚手架改为 Phoenix 版：`Makefile`（`make build` / `make check-version` / `make release`）与 `.github/workflows/release.yml`（Linux amd64/arm64、Windows amd64，产物 `phoenix_<版本>_<系统>_<架构>.zip`）；与 Makefile 重复的 `scripts/build.sh` 与 `scripts/ci-build.sh` 已删除，Lamplighter 专属的 `.github/ISSUE_TEMPLATE/new-service.yml` 与 `README_EN.md` 已删除。
- 底本改名完成后，再移植 Phoenix 差异功能（见下）。
- 移植 Phoenix 差异（源自已验证的 v0.0.20 树，按新底本适配）：
  - 自动/手动重置全套（`internal/engine/reset.go`）：周窗口耗尽且持有 reset credit 时自动消耗最早过期的一张并清除 CPA 本地冷却，宽限后自动点火；手动重置（`POST /reset`、每行“立即重置”按钮）不点火；5 分钟防重复，consume 只发一次（`Content-Type: application/json`）；credit 列表解析失败重试、无到期时间视为永不过期。
  - Telegram 通知渠道（`internal/notify/telegram.go`）：Bot Token + 分号分隔的多接收 ID，扇出顺序 Bark → Telegram → Webhook；三个渠道都没配才关闭通知；设置无效记 `lastNotifyErr` 进面板横幅；测试推送分渠道回显。
  - Webhook 与多 provider（codex/claude/antigravity/kimi/xai）及账号管理（拖动排序、名称、权重）按底本保留并经测试验证。
  - v0.0.18 通知文案（`internal/notify/phoenix.go`）：中文三组表情标题与账号（邮箱）/ 模型 / 5H / 7D / 状态 / 时间逐行字段，13 种示例逐字断言；触发与去重逻辑不动底本。
  - Did Codex Reset 经 `resetFeedSender` 适配器走通知扇出，发送失败仍标记已见，不再每轮重复播报。
  - 点火 fallback 链（`internal/providers/provider.go` 的 `Candidates`）：已配模型 → 列表候选 → `gpt-5-codex` 兜底（仅当它在列表中时），被拒两次即停；宿主 `model.execute` 错误详情（code/message/HTTP 状态）透传到面板。
  - 新增 `POST /check-models-key` 路由，页面经插件校验模型 key，不再直连 CPA `/v1/models`；Bot Token 保存修复（仅 `models_api_key` 走管理密钥拒绝与 checkKey、空 token 视为保持不变、密码框 `autocomplete="new-password"`、保存失败带具体原因）。
  - 默认值：提醒阈值 `20` / `10` / `5`，恢复模式 5 小时 `after_exhausted` / 7 天 `all`，重置提醒 5 小时 `off` / 7 天 `has_remaining`，额度图表默认不勾选；Release 自动检查默认关闭，手动 `POST /check-update` 仍可达。
  - 配置兼容：旧键只读映射（`alerts.thresholds` 仅当三个新阈值均未写时映射；`ignition.model` 仅当 `providers.codex.model` 未写时映射，已配的 `gpt-6-luna` 优先；`providers` 嵌套映射直读）；`parseYAML` 顶层键在 section 之后仍可读（回归测试用服务器真实配置形状验证）；`loadCreds` 跳过空 `auth_index`；无 5 小时窗口的组不进目标列表（后端过滤 + 页面空值保护）；Status 不下发 `config_token`，`models_api_key` 恒为空另给 `models_api_key_set`。
  - 面板 5 处 Phoenix 差异：立即操作卡名、每行立即重置按钮、重置设置区、Telegram 设置区、Webhook 设置区；无 logo；其余照底本。
