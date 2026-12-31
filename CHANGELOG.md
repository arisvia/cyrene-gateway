# Changelog

所有显著变更记录于此。格式基于 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本遵循[语义化版本](https://semver.org/lang/zh-CN/)。

## [1.17.3] - 2026-12-31

### Added
- **账号级每日自动签到与防风控调度策略**：支持在 CodeBuddy / Qoder 渠道详情页按账号开启每日自动签到（`PUT /api/usage/connection/{id}/campaigns/auto`，默认关闭），并在网关设置新增「每日活动自动签到策略」配置（触发频率 24h / 12h / 6h、UTC+8 最早触发时间、窗口随机延迟抖动与多账号错峰间隔）；当日已领取自动幂等去重，报错按 2 小时退避，无资格账号自动降频至 7 天复查，领取成功后即时刷新额度并触发配额冷却恢复。
- **连接级 Half-Open 单探针防惊群门控**：账号级或模型级冷却到期后仅放行 1 个恢复探针（最长持有 60s），并发请求自动切往同池健康账号，成功响应后恢复全并发；同时以持久化冷却字段为准，后台手动清冷却不会被残留内存状态误拦。
- **Provider 级连续 5xx 快速熔断器**：同一提供商 30 秒内有 3 个及以上不同账号返回 5xx（不计 429/401/403）时自动开启 20 秒快速熔断，到期后通过 Half-Open 单探针试探恢复，避免上游整体故障引发大账号池级联超时。

### Fixed
- **Gemini 原生协议多账号缓存亲和**：`SessionKeyFromContentFallback` 补齐对 Gemini 原生 `systemInstruction` / `system_instruction` 与 `contents` 首条用户消息的前缀哈希提取，保证多轮会话同账号 KV 缓存命中与租户隔离。
- **Antigravity 与 Qoder 上游错误状态闭环**：将两条独立转发链路的上游失败路径统一接入 `applyUpstreamErrorState`，使冷却、模型锁、Half-Open 门控与 Provider 5xx 熔断全链路一致生效。
- **CodeBuddy 签到业务码识别**：补齐 `1001`（今日已签）、`1002`（无资格）与 `1003`（活动已结束）数值业务码解析，避免定时签到将无资格或活动结束误报为错误。

## [1.17.2] - 2026-12-31

### Added
- **Gemini SDK `snake_case` 与 `X-Goog-Request-Id` 支持**：`GeminiToOpenAIRequest` 兼容 `google-genai` Python SDK / Google ADK 的 `snake_case` 字段（`system_instruction`、`generation_config`、`function_declarations`、`tool_config`、`function_call`、`function_response`、`inline_data`）；Gemini 原生透传链路统一转发 `X-Goog-Request-Id` 响应头。
- **Claude 5.6 协议兼容层**：新增 `SanitizeClaude56Request` 自动将 `thinking.type: "between_tools"` 转为 `"adaptive"` 并剥离不兼容的 `budget_tokens`，递归清洗工具与 `output_config.format.schema` 中的非标准 `nullable: true` 为 JSON Schema `type: [T, "null"]`，并支持新停止原因 `schema_enforcement_failed`。
- **Gemini 4 缓存写入 1.25× 计费预备**：`EstimateCost` 在 `CacheWrite` 未配置时，对 Gemini 4 / Helium 模型按基础输入价 `1.25×` 兜底估算缓存写入成本（对齐 2027-01-12 计费规则）。

### Fixed
- **Gemini 4 `MINIMAL` 降级保护**：`BuildGeminiThinkingConfig` 仅对 `gemini-helium` 输出 `thinkingLevel: "MINIMAL"`，`gemini-4-neon` / `gemini-4-hydrogen` 等其余 Gemini 4 模型自动降级为 `"LOW"`，避免上游 HTTP 400。
- **OpenAI Responses 持久化推理与后台折扣窗口**：存在 `reasoning.experimental.persistent` 时跳过默认 `reasoning.effort` 注入并清理冲突字段；存在 `background_options.completion_window` 时禁止强制转流式。
- **JSON 序列化防 HTML 转义与 64 位整数精度保护**：新增 `MarshalJSONNoEscape`（`SetEscapeHTML(false)`）避免 `<system>`/`&` 等标签被转义影响 Prompt Cache 命中；新增 `UnmarshalJSONPreserveNumbers`（`UseNumber()`）防止工具参数中的 64 位整数 ID 精度丢失。
- **OAuth 主动刷新比例退避与持久化**：当上游返回的有效期短于提前刷新窗口时，按剩余寿命比例设置并持久化 `nextRefreshAfter`，避免短尾会话触发每次请求的刷新风暴。

### Changed
- **更新上游 CLI 指纹基线**：同步更新 `GrokCLIVersionFloor`（`1.0.122`）、`KimiCLIVersionFloor`（`2.12.0`）与 `QoderCLIVersionFloor`（`1.2.8`）。

## [1.17.1] - 2026-12-26

### Added
- **统一上游限流重置时间解析与模型级冷却**：新增 `ParseRetryReset` 统一提取 HTTP 限流响应头（`Retry-After`、`anthropic-ratelimit-*-reset`、`x-ratelimit-reset-*`）与 JSON 响应体（`resetAt` / `extra.resetAt`、`retryAfterSeconds`、`retryDelay` 等）中的重置时间并夹紧至 `[1s, 24h]`；对明确按模型限流的响应（如 CodeBuddy `6004`）自动落盘至 `modelLock_<model>`，避免锁死同账号下其他可用模型。
- **四大下游协议错误与限流响应标准化**：统一 `OpenAI Chat`、`OpenAI Responses`（含 `/compact`）、`Anthropic Messages` 与 `Google Gemini` 的原生透传、via-Chat 适配、Combo 与 Embeddings 链路，在 `429`/`503`/`529` 时自动补齐 `Retry-After`（上限 `300s`）与精确 `X-RateLimit-Reset` 响应头，并将非标准上游错误体转换为对应下游协议的标准错误结构及 `reset_at` 字段。

### Changed
- **更新上游 OAuth / CLI 指纹基线**：同步更新 `ClaudeCodeVersionFloor`（`2.1.358`）、`GrokCLIVersionFloor`（`1.0.116`）、`KimiCLIVersionFloor`（`2.11.0`）、`CodebuddyVersionFloor`（`2.192.0`）、`QoderCLIVersionFloor`（`1.2.6`）以及 GitHub Copilot 默认指纹（`CopilotChatVersionDefault` `0.43.0`、`CopilotVSCodeVersionDefault` `1.151.1`）。

## [1.17.0] - 2026-12-25

### Added
- **OpenAI `/v1/responses/compact` 原生透传路由**：支持直接转发 Responses API 上下文压缩端点，保留 `OpenAI-Service-Tier` / `OpenAI-Beta` 请求头、401 自动刷新 Token、多账号故障回退与用量记账。
- **Anthropic Fast Mode 与 OpenAI/Gemini `service_tier` 计费及限流头透传**：提取 `usage.speed` 与响应 `service_tier` 并在计费时自动应用费率倍率（`fast`/`priority` 2×、`flex` 0.5×），同时在 `/v1/messages` 流式透传中转发 `anthropic-ratelimit-*`、`anthropic-fast-*` 与 `request-id` 响应头，并将 `speed`/`service_tier` 写入用量与请求明细。
- **Gemini 4 / Helium `thinkingLevel` 适配**：`OpenAI -> Gemini` 转译与原生 Gemini 透传按模型版本自动切换为 `thinkingLevel`（`MINIMAL`/`LOW`/`MEDIUM`/`HIGH`/`XHIGH`）并同步抬升 `maxOutputTokens`，避免 Gemini 4.x 收到 `thinkingBudget` 触发 HTTP 400。
- **入站重复 JSON 键拒绝（防模型映射/计费走私）**：对 `/v1/chat/completions`、`/v1/messages`、`/v1/messages/count_tokens`、`/v1/responses`、`/v1/responses/compact` 与 `/v1beta/models/*` 执行迭代式重复键校验，拒绝顶层或嵌套重复键载荷。
- **Anthropic 签名思考块前缀保护**：检测包含签名 `thinking` / `redacted_thinking` 块的请求（未显式声明 `prefix_mismatch_behavior: "drop_block"` 时），自动旁路 TokenSaver 与 LoopGuard 的前缀改写，防止在 Claude 5.2/5.6 上触发前缀校验 400。

### Changed
- **升级 Claude Code CLI 指纹基线**：将 `ClaudeCodeVersionFloor` 提升至 `2.1.354`。

### Fixed
- **双认证渠道成本口径错归修复**：补齐 `/v1/messages`、`/v1/responses`、`/v1beta/models/*` 原生透传、Combo 与 Qoder 链路遗漏的 `usageContext.AuthType`（及 Qoder `RequestID`），确保订阅折算与真实按量支出归类准确。
- **Anthropic `anthropic-beta` 头合并与流式推理统计修复**：改为去重合并 transport 基线与客户端多行 `anthropic-beta` 头（同步覆盖 `/v1/messages/count_tokens` 并补齐 OAuth 刷新），修复 Claude OAuth 通道静默吞掉客户端 beta 标志的问题；补齐 `/v1/messages` 流式透传丢弃的 `ReasoningTokens` 与 Responses `cache_write_tokens`、Gemini `TotalTokens` 归一化。
- **协议适配器与安全加固**：Gemini 路由改用 `strings.LastIndex(":")` 兼容含冒号模型 ID（如 `llama3:8b`）；为 Responses/Gemini 响应适配器 `WriteHeader` 增加防重入保护；过滤转译层显式 `null` 采样参数、修复 `output_config` 不含 `effort` 时回退读取顶层 `effort`、`ResponsesToOpenAIRequest` 保留 `service_tier`；`MetricsAuth` 改用常量时间密钥比较。

## [1.16.1] - 2026-12-15

### Fixed
- **CodeBuddy (CN / Intl) 上下游指纹与探活对齐**：补齐 CodeBuddy CN 流式会话关联请求头（`X-Conversation-Request-ID` / `X-Conversation-Message-ID` / `X-Root-Request-ID` / `X-Request-ID`）、账单与每日签到接口的 `X-Domain`，以及 CodeBuddy Intl `/v3/config` 目录探活的 CLI 请求头；`testConnection` 与 `handleTestModel` 统一复用 `PrepareUpstreamRequest`，修复上游探活返回 `HTTP 400`。
- **Antigravity 提示词脱敏、探针与配额恢复**：增强系统提示词中第三方 Agent 标识与 RFC 2119 术语的脱敏规则；连接探针对齐 `streamGenerateContent?alt=sse`、`resolveAntigravityModel` 与流内错误帧检查；配额恢复时正确自动释放池级与全模型冷却锁（`modelLock___all`），并仅在持久化成功后更新内存状态。
- **Qoder 与通用模型测试 SSE 解析加固**：修复 Qoder 单模型测试遇到 SSE 元数据行或排队控制帧时过早中断的问题，忽略 2xx JSON 响应中的假值 `error` 字段，并对错误摘要做 UTF-8 安全截断与 HTML `<title>` 提取。
- **冷却状态与退避分类修正**：非退避类冷却重置 `BackoffLevel`，并防止 CodeBuddy `11128` WAF 退避与鉴权/封禁错误被误判为配额限流。
- **启动参数与路径展开**：`-data-dir` 与 `-dashboard` 均支持 `~` 家目录展开，并对齐 README 命令行参数说明。

### Changed
- **CodeBuddy 扩展脱敏规则缓存**：按环境变量原值缓存 `CYRENE_CODEBUDDY_EXTRA_RULES` 编译结果并折叠相邻中性词，避免每次请求重复编译正则。
- **文档更新**：为 README 添加项目横幅图。

## [1.16.0] - 2026-12-10

### Added
- **基于 models.dev 的请求成本估算**：`usage.cost` 不再恒为 0，记账时按 models.dev 费率卡计价，支持长上下文与缓存读写分档；仅按上游真实上报的 token 计费，未匹配到费率的行标记 `price_unknown`。
- **不透明上游 ID 经 display_name 定价**：models.dev 未收录的渠道（如 Qoder 的 `qmodel_latest`）按目录显示名精确匹配费率，定价路径记入 `meta.price_via`。
- **成本口径区分（实际支出 / 订阅折算 / 未计价）**：新增 `meta.price_basis`，按连接自身认证方式判定；成本 KPI 扣除订阅折算部分并提示扣除额与未计价条数。
- **RTK 测试输出结构化过滤**：`go test -json` 与 pytest 输出不再首尾截断，保留全部失败证据、丢弃通过用例噪音。
- **文件查看类工具豁免压缩**：`read` / `view` / `cat` 等磁盘原样视图的工具结果在所有压缩级别下保持不变，避免后续 Edit 字节失配。
- **上游 TLS 密钥交换组收敛**：默认仅提供 `X25519:P-256:P-384`，规避中间设备重置连接；可用 `CYRENE_TLS_ECDH_CURVES` 覆盖。

### Fixed
- **流式缓存写 token 少计**：补齐 Anthropic SSE 聚合中遗漏的 `CacheWriteTokens`。
- **费率匹配错误**：渠道自有费率卡优先于 canonical 跳转，并修复带厂商前缀的费率卡查不到、GLM 渠道指向转售商、第一方厂商名单缺失与 Antigravity Claude 模型无法定价。
- **成本显示回落 `$0.0000`**：空窗口、全订阅窗口与历史行按口径渲染，缺失口径字段的历史行按未计价处理。
- **RTK 测试输出误判与丢证据**：修复非测试内容被误判删除、pytest 失败详情被内部横幅截断、重复运行时较早的失败被覆盖、未到终态的包被整体丢弃。
- **控制字符归一化**：修复 CRLF / `\r\r\n` 文本被当作终端重绘清空，以及 `ESC N` / `ESC =` 等非 CSI 转义序列残留。
- **`CYRENE_TLS_ECDH_CURVES` 静默失效**：覆盖值现可恢复后量子混合组，未识别条目记录告警。

## [1.15.1] - 2026-12-03

### Added
- **多账号路由偏好设置（缓存亲和 / 均衡消耗）**：系统设置页与 `Settings` API 新增 `accountRoutingStrategy` 选项，支持在「缓存命中优先（会话亲和）」与「配额均衡消耗（轮询分散）」之间实时切换，默认保持会话亲和。
- **API 密钥日/月配额预算控制**：支持为单个 API Key 配置每日与每月 Token 预算上限。
- **模型按近 30 天用量排序与前端状态持久化**：模型列表按近 30 天用量排序，用量/日志/模型检索视图状态持久化至 URL，并将前端组件库升级至 `cyrene-ui` v0.3.0。

### Fixed
- **流前 SSE 首帧报错与全链路账号故障转移**：将 HTTP 200 SSE 首帧额度/权限错误信封（含 Qoder `pricingUrl`/套餐拒服与通用流前错误）及 HTTP 200 零有效输出纳入流前预检，在未提交响应头前自动冷却问题账号并切换同级账号；修复 Combo 队列参数传递、Responses/Gemini/Messages 混用池的请求体隔离与 `X-Cyrene-Session-ID` 透传、以及流未真正输出前提前清除账号错误退避的问题。
- **Responses `input` 形态会话亲和识别**：补齐 `/v1/responses` 数组与字符串 `input` 的首轮用户输入提取与内容指纹区分，修复无 `session_id` 请求头客户端共享系统提示词时误碰撞到同一亲和锁的问题。
- **设置鉴权防护与并发缓存一致性**：拒绝 `/api/settings` `PUT`/`PATCH` 的 JSON `null` 载荷并按大小写无关方式剥离/保留 `passwordHash` 与 `hasPassword`；为数据库设置缓存增加代数防 stale 覆盖保护，同时对上游传输层异常中的 URL 查询参数进行脱敏。
- **OAuth 瞬时刷新重试、跨协议翻译与计费留痕修复**：区分 OAuth 刷新瞬时失败并单次重试，完善 Claude `thinking_tokens` 推理统计、联集工具 Schema 展平、并行 `functionResponse` 顺序对齐及客户端中途断流用量记录，升级 Antigravity 指纹基线并修复渠道总开关状态显示与 404/503 错误语义区分。

## [1.15.0] - 2026-11-30

### Added
- **全局快捷命令面板与可折叠侧栏**：新增 `Ctrl/Cmd+K` 全局命令面板支持页面跳转、已接入渠道直达与快捷动作，并将导航外壳迁移至支持断点收起和状态记忆的 `AppShell`。

### Changed
- **前端界面组件库切换至 `cyrene-ui` v0.2.0**：移除本地重复基础组件、图标及样式表，在详情弹窗、统计表格、配额紧凑分页、演练场模型检索、设置排除标签与复制操作中统一接入共享高阶组件。

### Fixed
- **Qoder 思考等级透传与路由绑定修复**：恢复请求体 `model_config.source` 避免被上游静默降级为无思考未计费模式，完整转发 `reasoning_effort`/预算/采样参数、区域 `session_type`（`qoderclicn`）、目录 `thinking_config` 识别及配额/通知 SSE 控制帧过滤，并升级 CLI 基线至 `1.1.101`。
- **首屏主题与壁纸透明度初始化修复**：修复 `theme-init.js` 在 `surfaceAlpha` 为 `0` 或缺失时的跳过与赋值问题，并消除壁纸激活后的残留色相偏转与高亮闪烁。

## [1.14.1] - 2026-11-28

### Added
- **RTK 压缩级别选择与 OAuth/CLI 快捷排除推荐**：RTK 新增 `lossless`（仅无损清洗）、`balanced`（温和截断）与 `aggressive`（标准压缩）三档选择；Token 省流排除面板的快捷推荐切换为 OAuth/CLI 转接渠道。
- **后台历史日志定期自动清理**：新增 90 天保留期的每日后台日志清理任务，防止 `usageHistory` 长期无限增长，并在清理后同步失效用量统计缓存。

### Changed
- **循环守卫跟随 Token 省流排除名单**：`loopGuardEnabled` 在全上游路径统一遵守 `TokenSaverExclude` 排除规则，避免对 OAuth/CLI 原生代理渠道重复注入控制指令。

### Fixed
- **四大协议原生直通的 RTK、循环守卫与断流收敛修复**：补齐 Responses `function_call_output` 压缩与 Responses/Gemini 循环守卫检测，修复 Responses/Gemini 原生直通 SSE 聚合在流中断时误报 HTTP 200 及混合账号池轮换偏差，并统一后端 `rtkLevel` 校验与多协议排除匹配口径。
- **OpenAI→Anthropic 跨协议翻译补齐**：补齐 `cache_read_input_tokens` 映射、工具调用前的 `<think>` 缓冲刷新，并收敛为单次终态 `message_delta`，消除跨协议流式事件错位。
- **CORS 允许头与优雅退出细节收口**：补齐 `X-Cyrene-Tool-Slimmer` 与 `X-Cyrene-No-Cache` 跨域预检放行头，并在停服前提前取消后台定时同步协程。

## [1.14.0] - 2026-11-27

### Added
- **`/v1/responses` 与 Gemini 同协议无损直通**：原生支持 Responses 与 Gemini 协议的渠道绕过 OpenAI Chat 中转，直接透传请求体并保留原生思考、工具与签名语义，同时补齐对应的账号池轮换、Token 省流与 LoopGuard 注入。
- **思考等级对齐与推理内容回传**：补全 Anthropic/OpenAI/Responses/Gemini 间的思考内容回传与思考等级映射（含 `developer` 角色识别与内联指令支持），并在 Antigravity 链路透传 `thoughtSignature` 避免多轮工具调用断链。
- **演练场推理强度面板**：Playground 参数面板新增 `reasoningEffort` 选择，统一适配 Chat Completions、Responses、Anthropic 与 Gemini 四套协议载荷。

### Changed
- **设置与 KV 读缓存及用量索引优化**：为数据库 `Settings` 与 `KV` 增加内存读缓存及写失效，优化用量聚合的时间范围索引扫描与单遍 JSON 解析，并同步补齐 `schema.sql` 缺失列与索引。
- **历史兼容垫片与死代码清理**：统一媒体与管理面 `api-key` 认证类型口径，收紧 `models.dev` 缓存信封与 OAuth 设备流驼峰字段，删除后端零引用遗留函数与前端废弃 store 导出及旧版缩略图迁移逻辑。

### Fixed
- **Combo 流式缓冲与工具/思考转换缺陷**：修复 Combo 流式切换未清空缓冲、跨协议工具参数与 `tool_choice`/`disable_parallel_tool_use` 丢失、`<think>` 标签与多块流式边界错位等核心链路问题。
- **演练场对比重复与流式渲染抖动**：修复多模型对比重复追加提示词的问题，改用 `createStore` 细粒度更新消除流式输出期间的整页重建。
- **容器与发版流水线对齐**：补齐 `.dockerignore` 与 `Dockerfile` 版本参数注入，并在 `release.yml` 补充 `gofmt` 检查与 Docker Job 的构建依赖门禁。

## [1.13.0] - 2026-11-25

### Added
- **主流 CLI 客户端版本自动跟随 npm**：Claude Code、Grok Build、Kimi Code、CodeBuddy、Qoder CLI 与 OpenCode 共享一套 npm 版本追踪器（配离线基线与环境变量固定），Copilot 版本头同样支持环境变量覆写，避免上游版本淘汰导致 426 或新模型不可见。

### Changed
- **Grok 与 Kimi 协议指纹对齐真实客户端**：Grok 请求改为按用户消息轮次动态递进 `x-grok-turn-idx` 并为同会话固定 `x-grok-session-id`；Kimi 对话与令牌刷新统一基于凭据生成确定性设备 ID，不再每次请求随机漂移。

### Fixed
- **Qoder 排队调度与 COSY 协议修复**：上游排队时优先切走空闲账号并区分真实排队与套餐拒服，修复排队预算耗尽落空误报 502 的漏洞，同时透传 `Cosy-Organization-Id`、保留重试 `request_id`/`is_retry` 并补齐超长上下文报错提示。
- **Codex Responses 流式终止事件补全**：流式解析新增识别 `response.done` 终止事件，避免只发 `response.done` 的上游响应被误判截断。
- **模型三面口径与连接配额快照一致**：统一 `/v1/models` 列表、按名检索与调用解析的模型名拼写，并修复更新连接记录时覆盖擦除配额到期时间戳的问题。

## [1.12.0] - 2026-11-17

### Added
- **模型检索端点**：新增 `GET /v1/models/{id}` 与 Gemini 形 `GET /v1beta/models`（含按名检索），检索结果与列表同源逐字一致；被 API key 白名单排除的模型返回与未知 id 完全相同的 404，不泄露存在性。
- **模型发布日期 `created`**：客户端与管理面条目下发上游真实发布时间（取自 models.dev `release_date`），控制台模型面板显示日期；无可信来源时留空而不编造。
- **CodeBuddy 改写出声与长度门旋钮**：任何被中和的提示词都记录日志，CN 侧长度门可用 `CYRENE_CODEBUDDY_CN_MAX_SYSTEM_LEN` 调整（`0` 为关闭）。

### Changed
- **CodeBuddy 身份筛查只替换命中片段**：此前整段 system 被换成中性句，会连带丢掉调用方的项目规则与管理面按 key 注入的系统提示；现在仅替换命中的身份句，标签式命中替换为同名标签。
- **`qoder-cn` 优先级提升至 20**：两个 Qoder 部署共享同一 `qmodel_*` 目录，而裸模型名按注册表顺序解析；国际站被上游长时间排队时裸名不再确定落到它，显式 `qoder/...` 仍走国际站。

### Fixed
- **未被上游服务的请求现在写入请求明细**：无可用凭据、账号池全冷却、failover 走尽、客户端在排队中挂断等出口此前只回一段 JSON 错误、明细里查无此条；现按 503/502/499 记录原因与耗时，但不写用量行。
- **裸模型名路由不再随机漂移**：同一裸名被多个提供商缓存时 `ResolveModel` 走 map 随机迭代，同一请求可能每次换上游；现按注册表顺序确定解析，与列表和检索口径一致。
- **models.dev 目录抓取时刻持久化**：缓存时间戳此前不落库，过期判断自我失效导致目录永不刷新；现与目录同键写入 KV，启动仅在过期或为空时后台取。
- **CodeBuddy 筛查的旁路与长度门纠正**：裸对象 content、顶层 `system`/`instructions` 字段等非字符串形态此前可绕开中和；CN 长度门改按字符计数（对齐上游 JS `string.length`）并在 loopguard、token-saver 注入之后重测。

## [1.11.2] - 2026-11-16

### Fixed
- **上游模型目录不再永久陈旧**：24 小时缓存过期判断此前全仓无调用点，且后台同步只取每个提供商的首个连接，凭据一失效目录就冻结；现在读到过期缓存会后台重取，同步也会遍历该提供商的全部活跃连接。
- **`/v1/models` 补齐客户端可读的名称字段**：OpenAI 兼容的发现器只读 `id`/`name`/`object`，此前仅下发 `display_name`，下游一律回落到裸 `provider/model` 当显示名；同时非组合条目的 `object` 恒为空串。

### Changed
- **管理面模型元数据读写对齐**：`POST /api/providers/{id}/models/meta` 请求体改用 `name`，与 GET 响应同名；存储格式不变。

## [1.11.1] - 2026-11-14

### Fixed
- **Antigravity ToS 封禁不再被降级为短锁**：配额窗口停放误把 24 小时账号级 TOS 封禁当配额耗尽，清空全局冷却换成 15 分钟模型锁致反复重试；现账号级封禁保留整账号长停放。

## [1.11.0] - 2026-11-14

### Added
- **Antigravity 思考深度取自上游目录**：推理档位改读目录声明的 thinkingLevel 数值而非模型名后缀硬编码，上游新增或改名档位无需发版。
- **配额面板支持纯百分比行**：上游只给剩余比例、无绝对总量的配额桶不再伪造请求数总量，按百分比渲染。
- **Antigravity 系统提示内容筛查规避**：对已知触发上游 429 内容过滤的 RFC 2119 措辞做语义改写后再转发，降低「429 标记→账号封禁」风险。

### Changed
- **配额行一律以上游字段为键**：各 Provider 配额桶的键与显示名改取上游 bucketId、模型 id 或包名，删除硬编码标签与按模型名前缀聚合的假池。
- **Antigravity 媒体模型只认实时目录**：图像与联网搜索列表删除静态注册表，上游标记 disabled 的占位模型不再进入缓存与列表。
- **上游错误先按结构化码分类**：错误分类优先匹配 error.code/status 机器码，再退回措辞与 HTTP 状态，避免上游改文案即漏判。

### Fixed
- **Antigravity ToS 封禁长停放与真实探测**：识别 TOS_VIOLATION 账号级封禁停放 24 小时而非 2 分钟反复轮换，连接测试补生成面探测，配额正常但生成被封时面板不再假绿。
- **Antigravity 配额按上游窗口停放**：Argon 独立周池、Hydrogen 归 Gemini 家族池，耗尽只锁同窗口模型，不再按模型名误判整账号。
- **模型路由与重放纠偏**：裸 claude-* 在 anthropic 无连接时改投已连接的 Claude OAuth、未识别模型不再兜底投 openai，且仅重放陈旧套接字错误避免重复计费。

## [1.10.2] - 2026-11-12

### Added
- **每日额度领取（Campaign）**：Qoder 与 CodeBuddy/WorkBuddy 每个账号的每日赠送额度（Qoder 100 credits、CodeBuddy 加油站签到）现可在 Provider 详情页按账号一键领取，网关复用上游客户端自身的活动接口并做幂等处理，重复领取回报「已领取」而非报错；国际版 Qoder 为账号级投放（Teams/Enterprise 席位账号不在活动范围），CodeBuddy 国际版签到接口已就绪但上游尚未对免费个人账号开放。

### Changed
- **模型元数据补齐收敛为单层**：删除内置静态模型表，缺失的上下文/最大输出/能力等字段统一在写入模型缓存时用 models.dev 补齐一次，详情页与 `/v1/models` 均直读该缓存；此前 Gemini/Vertex、Qoder、Antigravity 等上游不下发规格的模型在面板显示为空的问题随之修复，两处显示口径保持一致。

### Fixed
- **删除连接后残留禁用标记**：删除某 Provider 的最后一条连接时连带清除其 `provider/*` 作用域的禁用模型标记，避免新建同 Provider 连接继承上一账号的静默 403；裸名全局禁用与其他 Provider 的标记不受影响。
- **CodeBuddy 国际版模型同步 502**：模型目录仅在 CLI 身份下下发，改用 CLI 指纹抓取 `/v3/config` 后同步恢复（国际版取回 26 个模型），聊天链路仍保持 IDE 身份不变。

## [1.10.1] - 2026-11-11

### Fixed
- **禁用模型裸名后缀误伤**：修复 `IsModelDisabled` 针对裸模型名执行全局后缀匹配导致不同 Provider 同名模型被误杀的问题（如禁用国际版 `codebuddy/deepseek-v4.1-flash` 会导致国内版 `codebuddy-cn` 或裸名请求返回 403）；收口为精准匹配并在路由确定具体 Provider 后按目标通道校验。
- **上游算力饱和（14003）与账号轮换解耦**：错误分类器识别上游全局模型饱和状态（如 CodeBuddy 14003 `Model busy`），避免在同一通道下无意义轮换所有账号导致请求堆积超时；Combo 模式下检测到饱和直接跳出当前模型账号循环并平滑降级至下一个候选模型。
- **拓扑图竖直辐条轴对称镜像**：修复垂直方向辐条因法向量计算符号导致 180° 中心旋转而非水平轴对称的问题。

## [1.10.0] - 2026-11-03

### Breaking
- **模型字符串不再接受 provider 简写**：此前 `qd/qmodel`、`oai/gpt-4o`、`ag/gemini-2.5-flash`、`cbcn/...` 这类 2–5 字符前缀会在请求解析时映射到规范 id。这套别名在 chat、embeddings、媒体路由、provider 写入、模型解析与停用开关六处各需要一次解析，并且让同一上游存在两种写法。现已移除：`ResolveProviderAlias`、别名表与 `ProviderInfo.Alias` 字段全部删除，请求中的 provider 前缀按原样处理。**迁移**：把请求里的简写改成完整 id（`oai/gpt-4o` → `openai/gpt-4o`，`qd/...` → `qoder/...`）。面板写入的连接不受影响——写入路径此前同样经过解析，库中不存在以简写存储的行。

### Added
- **视频生成工作台**：视频端点（`POST /v1/videos/generations`、`GET /v1/videos/{id}`）已具备路由、账号轮换与任务登记，但面板没有入口，只能 curl 调用。现补 `video` 页签，复用既有提交路径。视频是唯一异步类型：`POST` 返回任务 id，成品需轮询获取，故新增轮询（3 秒起步按 1.5 倍退避至 15 秒上限），并以打开/关闭时自增的令牌取消过期轮询，避免写回已关闭的面板；轮询请求静默，上游抖动不会每几秒弹一次错误提示。结果地址兼容顶层字段与 `data[]` 内嵌两种形状。

### Fixed
- **拓扑图上下辐条为直线且视觉过长**：弯曲权重取 `x/len`，竖直辐条 `x = 0` 时权重归零，恰好是屏幕上最长的一对辐条保持笔直。现权重保留符号并加下限，所有辐条至少弯曲同等幅度。另外卡片宽度远大于高度，竖直辐条两端仅被卡片遮住约 30px，而横向与斜向辐条进入卡片矩形时遮蔽更多，实测可见长度 128px 对 85px。纵向半径压缩比由 0.80 调至 0.65 后三者约为 93/85/88px，差值落在不可辨认范围，同时比 0.62 保留更多纵向空间。
- **估算成本恒为 0 却展示为 $0.00**：`usageHistory.cost` 一直写入零值——`recordUsage` 未设置该字段，也没有任何按 token 定价的路径，因此总额与逐行费用全为 0，界面读起来像「确实没有花钱」而非「此项未统计」。现将 KPI 卡与明细费用列置于开关之后，关闭时显示破折号。真实计费需要先解决价格表以 model id 为键导致的串价问题（实测 8933 个模型中 836 个同名不同价），以及 provider id 到价格表命名空间的映射，另行处理。

## [1.9.2] - 2026-11-03

### Added
- **请求明细:输出速率、对话轮次与缓存命中**:此前明细只有 token 总数和总耗时,看不出请求快慢与上下文规模。现补三项——输出速率由 `补全 Tokens ÷ 总耗时` 现算(不含 prompt,因 prompt 在生成前计费,计入会让 prefill 重的请求虚高并抹平模型间差异);轮次为请求中 `user` 消息的数量(`assistant`/`tool` 是模型自身历史,不算新一轮);缓存命中率按 `cached / prompt` 计算。三者从下次请求起记录,历史行无法回填。
- **多维用量分析改为并列表格**:原先是「维度 × 指标」矩阵却一次只展示一个格子,比较两个 provider 需要反复切换下拉框。现改为表格同屏呈现请求量、缓存命中率、成功率与费用,按请求量排序,失败数附于请求数之后;输入/输出/总 Token 移入行 tooltip,信息不丢且不占列。窗口级缓存命中率加入顶部 KPI。

### Changed
- **客户端识别改为解析 UA,不再维护规则表**:原实现是一份 32 条 UA 子串的硬编码清单,必然滞后——新 CLI、改名产品、SDK 小版本变动都会静默落入「其他」,而这恰是最该读的维度。现改为解析 UA 自带的 `<product>/<version>` 结构,网关不认识的工具也能按自己的名字出现,无需发版。产品名与版本分开记录,版本以徽章挂在客户端名下而不拆行,避免十几个补丁版本变成十几行。解析对调用方可控的输入做小写化、标点裁剪与长度上限(64/32 字节),`/1.2.3` 之类无产品名的 UA 直接拒绝而非把版本当成客户端名;`Mozilla/` 开头的整体保留为 `browser`。历史数据中的旧分类 ID 仍按原样映射展示。
- **Provider 卡片说明改为悬停提示**:卡片底部那条常驻说明(「官方标准接口」或 provider 的 `authHint`)占一行固定高度,只为让网格等高,却把协议/优先级挤到下方。现改为品牌名旁的提示图标,tooltip 内容为重组摘要:协议的真实形态、凭据方式、能力范围,最后才拼接 provider 自身的提示。媒体类 provider 由后端依据其 kinds 生成 `AuthHint`(如「支持能力: stt」),该情形下不再重复能力子句。移除该行后协议栏得以上移。

### Fixed
- **拓扑连线手性导致观感别扭**:所有辐条此前朝同一方向弯曲,整圈构成「风车」式手性,视线会跟着绕圈而非看作对称中心。现将侧向偏移按 `x/len` 缩放,符号自动跟随左右侧:镜像辐条反向弯曲,竖直辐条退化为直线,左右等量反向——是真正的镜像而非旋转。
- **拓扑脉动速率固定不变**:传输脉冲此前恒为 0.95s,700 tok/s 的 provider 与 20 tok/s 的看起来一模一样。现依据事件的 token 数与耗时推导节奏,按对数映射并钳制在 0.35–1.25s:快而不频闪,慢而不凝滞。吞吐未知时保持原默认值,尾随脉冲按当前周期比例错开,任何速度下都保持均匀间距。

## [1.9.1] - 2026-11-03

### Fixed
- **图标彩色/单色混用**：LobeHub 对多数品牌同时提供单色与 `-color` 变体，仓库此前逐次引入时选择不一，导致 20 个彩色、29 个跟随主题单色并存，观感上像渲染缺陷。现将 14 个本有彩色变体的资产统一换为彩色（运行时与构建期两份副本同步），其余 15 个上游确无彩色变体（`anthropic`、`openai`、`xai`、`elevenlabs` 等）保持单色。**Cartesia 补充官方标志**：此前因 LobeHub 无条目而退回首字母徽标，现以厂商 180×180 官方图封装为内嵌 PNG 的 SVG，不再留空。
- **图标约束缺失**：`AGENTS.md` 规则 6 明确「有彩色版必取彩色、两份副本同步、上游无条目时用厂商官方标志」，并新增两条测试防止再次引入错误变体或两侧副本漂移。

## [1.9.0] - 2026-11-03

### Added
- **按额度到期时间调度账号**：订阅额度到期即作废，此前同一优先档内一律轮询，快过期的账号会被闲置、慢过期的被提前打干。现将账号级截止时间（剩余额度桶中最早的 reset，支持绝对值与百分比两种口径）随配额抓取持久化，并在轮询时优先消耗紧急组；档位语义与优先级完全不变，紧急的备用账号不会抢占健康主账号。优先级档、会话亲和与既有轮换在无截止时间时行为与旧版完全一致。
- **Xiaomi MiMo 双区**：按量付费（`sk-`，`api.xiaomimimo.com`）与 Token Plan（`tp-`/`ttp-`，区域化 `token-plan-{cn,sgp,ams}` 端点）是两套互不通用的凭证，故 Intl 与 CN 作为独立 provider 提供。
- **Cline 与 Kilo Code**：Cline 的 OAuth JWT 需 `workos:` 前缀（ClinePass `clp_` 密钥原样透传）；Kilo Code 使用非标准设备码流程且令牌长效。两者的模型目录均走公开实时接口，不硬编码列表。
- **新增 API/media provider**：Mistral、Perplexity、Cohere、Fireworks、Together、DeepInfra（均 OpenAI 兼容，复用既有传输与解析）；fal（图像）、Cartesia（TTS）、AssemblyAI（STT，唯一异步流程，已归一为 OpenAI 契约）。

### Fixed
- **同一时钟刻度的请求明细被合并**：Windows 上 `time.Now()` 仅约 15.6ms 分辨率，失败尝试与重试可产生相同主键，`ON CONFLICT DO UPDATE` 静默把两行审计记录并成一行。现改为进程内严格自增序列，既保持时间有序又不重复。
- **媒体 provider 元数据缺失**：媒体卡片此前缺少品牌色、官网与控制台链接，密钥链接另存在一张只覆盖 13 家中的 7 家的表；现统一到 `MediaProviderInfo` 并与聊天 provider 共用同一份品牌元数据。
- **模型目录 URL 推导与个别端点**：修复 base 本身即目录时 `.../models/models` 的重复拼接；minimax/minimax-cn 指向无目录的 anthropic 主机；vertex 的 `/models` 需项目与区域作用域，改为内置目录。
- **fal 与 AssemblyAI 请求形状**：fal 的 `image_size` 必须为整数（原先发送字符串会被校验拒绝），其 `{"images":[{url}]}` 响应现归一为 OpenAI 契约；AssemblyAI 只接受其服务器可访问的 URL，改走先 `/v2/upload` 再提交的两步流程。

### Security
- **`/api/registry` 泄露 OAuth client secret**：`ClientSecret` 此前会随 provider 元数据序列化返回，而该接口在默认未开启强制登录时对局域网可达，两个 Google OAuth secret 因此可被任意调用方读取；现该字段彻底排除出 JSON（WebUI 从未读取，OAuth 全程服务端执行），历史中的值保持原样且不可轮换（属上游客户端应用凭证）。
- **媒体出站 URL 可被请求体操控**：`voice`、`model`、`response_format` 未转义即拼入上游 URL，持有任意网关密钥的调用方可做路径穿越或追加查询参数，从而在携带网关自身凭证的请求上选择任意端点；现统一 `PathEscape` 与 `url.Values` 构造。
- **模型目录错误文本携带 API key**：查询串鉴权（Gemini 目录）会把 key 放进 URL，而 `*url.Error` 保留完整 URL，其文本此前直接进入 API 响应与系统日志；现脱敏后再包装。`LoadModelsDevCatalog` 收到 nil client 时改为失败关闭，不再构造绕过 SSRF 校验的裸 client。

### Changed
- **客户端指纹集中管理**：Antigravity、CodeBuddy、Kimi、Grok、Qoder、OpenCode、Copilot 的 UA / 版本 / 元数据各归一处常量，所有调用点引用同一来源，避免逐处复制导致的漂移；Qoder 与 OpenCode 原先在少数端点上发送第二套非 CLI 身份，实测无契约依据，现统一为单一身份。

## [1.8.6] - 2026-10-31

### Fixed
- **媒体与 Combo 路径并入池级熔断**：antigravity 图像/搜索等媒体调用与 Combo 成员账号此前在单一配额池耗尽时仍会冷却整个账号（与 1.8.5 修复的聊天雪崩同型、方向相反），并连带同账号 Claude 池停摆；现共享同一池级锁语义，且媒体账号轮换开始识别池锁，不再反复撞击已耗尽的账号。

## [1.8.5] - 2026-10-31

### Fixed
- **antigravity 单池耗尽不再熔断整账号**：Claude/GPT 的 5 小时配额窗口打干后，此前会把整个账号全局冷却 15 分钟，连带同账号仍有 90%+ 余量的 Gemini 与 Argon 池一起 503 雪崩。现按 Google 真实配额结构（Claude & GPT / Gemini / Gemini 4 Argon 三个独立池）精确降级为池级锁：仅耗尽池内的模型轮换到其他账号，其余池持续服务。
- **配额面板 Argon 独立池**：Gemini 4 Argon 的独立周额度组不再并入 Gemini 组展示，修复键冲突互相覆盖。

## [1.8.4] - 2026-10-31

### Fixed
- **antigravity 模型工具调用参数粘连与历史回放丢失 ID**：流式工具调用 delta 此前沿用单事件内部下标而非单调累加 slot，并行工具调用被错误聚合为单个拼合 JSON；OpenAI 消息转 Gemini 历史时遗漏 `tool_call_id` 透传与缺失兜底，导致模型在多轮对话中触发 400（`tool_use.id: Field required`）。现为流分配全局自增 slot，并完整回传与保底生成 call ID。
- **antigravity 长文本与多轮中断截断伪装为成功**：非流式 `FinishReason` 被忽略且流式 `MAX_TOKENS` 未翻译为 OpenAI `length`，上游截断时客户端误收到 `end_turn`；扫描器超时/断流时原样发送 `[DONE]` 帧，导致中断被当成正常完成并记录 200。现统一走 `antigravityFinishToOpenAI` 映射漏斗，流异常与内联错误帧如实抛出并在断开前闭合已打开的 content block。
- **antigravity 错误响应透传与状态常态被污染**：上游通过 HTTP 200 SSE 下发的内联配额与限流错误此前未被捕获并被吞噬；单 Google 账号凭据发现失败直接向客户端透传 400 且阻断备用账号轮换；成功调用后未重置健康状态导致偶发错误永久钉死连接。现将发现失败标记为可重试、解析内联错误帧、并在非流式路径上对可回退错误实施同轮转移，调用成功后同步重置连接状态。
- **antigravity 视觉输入与工具高级参数适配**：图片输入在此前扁平化为纯文本时被静默丢弃导致纯图请求 400，现转换回 `inlineData`；透传 `stop` 与 `top_p` 字段；大整数数字工具输出保留精度防 float64 截断；工具报错标志 `is_error` 前缀折叠进文本以供 Claude 感知；RTK 工具输出压缩支持内存切片。

## [1.8.3] - 2026-10-30

### Added
- **会话亲和覆盖无会话字段的 agent 客户端**：显式字段之外新增具名会话头白名单（`X-Session-Id`/`X-Conversation-Id`/`X-Grok-Conv-Id`，值经字符集校验）与「API 密钥作用域 + system + 首条用户消息」内容指纹兜底，pi/opencode/aider 等不携带任何会话标识的多轮对话从此也能钉定上游账号提升缓存命中；指纹跨租户隔离、仅 SHA-1 进入内存表。
- **媒体管线容灾与响应契约统一**：图像/TTS/STT/视频/网页抓取/搜索全部接入账号级故障转移走查（429/配额/5xx/网络错误自动换号并冷却，请求级 4xx 仍立即终止），且 Gemini 图像与 TTS、Stability 图像、Deepgram/Gemini STT 的上游原生响应统一归一为 OpenAI 契约（`b64_json` 图像数组、裸音频字节配 `audio/*` Content-Type、`{"text":...}` 转写），此前这些提供商会把 generateContent JSON 信封原样透传、下游 SDK 解析即失败；媒体出站并入代理池保证（含强制代理永不直连），媒体调用计入用量历史与图表，视频 job 注册到创建账号使状态轮询免 provider 参数。

### Changed
- **antigravity 思考档位解析去除死家族硬编码**：`gemini-3.5-flash`/`gemini-3.1-pro` 的逐家族特判（含 low→extra-low 错档映射）删除——线上目录已无这两个家族，特判只会把请求钉到不存在的模型 ID；档位解析统一为「模型后缀优先 → 目录精确命中 → 目录内 tier 探测 → 通用后缀兜底」，对 claude 系 tier 模型同样生效；`extra-low` 保留为合法 tier 词表（后缀解析与防错档需要）。

### Fixed
- **用量界面模型名显示不统一**：聊天行记录裸模型 ID 而模型目录以 `provider/model` 全名发布，明细日志/多维用量/实时事件里同一模型有的显示友好名有的只剩裸 ID，媒体搜索行还因写入全名在用量分析里分裂成独立桶；展示名解析现按行内提供商优先精确匹配全名（跨提供商同名裸 ID 也能正确定名）、裸 ID 镜像兜底，副行统一显示规范 `provider/model` 全名，媒体用量写入剥离提供商前缀与聊天对齐。
- **Web 搜索面因引擎被禁用而整体消失**：antigravity 搜索的硬编码引擎（gemini-2.5-flash/pro）一旦在聊天侧被禁用（成本管控常见操作），媒体列表与默认引擎双双落空、搜索页签空白；搜索引擎现从提供商实时模型目录动态匹配（Gemini 家族 chat 引擎、排除图像型号）并保留静态活跃档兜底，无模型请求自动落到首个未禁用引擎、全禁时返回明确 503；禁用门禁本身保留（显式点名被禁引擎仍 403）。
- **Combo 链路的会话亲和补全**：命中 Combo 模型的 Anthropic Messages 请求原本先于会话标识解析就移交聊天管线（翻译后的 OpenAI 请求体不携带 `prompt_cache_key`/`session_id`/`metadata.user_id`），多轮对话被轮转打散、上游 KV 缓存保护失效；标识解析现前置到移交之前并经请求头传递。
- **客户端断连不再误伤账号池**：Anthropic Messages 直通在客户端中途断开时，传输层取消错误不再计入账号冷却并级联故障转移——此前单个用户挂断可把该提供商全部账号逐一切入冷却。
- **Embeddings 成功后清除错误状态**：`/v1/embeddings` 在 4xx/5xx 持久化限流与退避状态后，后续成功不再清除（对仅提供嵌入流量的账号是永久隔离）；成功现在与聊天管线同步重置。
- **提供商详情页顶部开关水合窗口期空操作**：`/api/providers` 列表尚在加载时点击顶部组开关只触发刷新、不改变任何账号状态；现回退为直接切换当前已加载连接。

## [1.8.2] - 2026-10-28

### Added
- **会话亲和负载均衡(上游 KV 缓存保护)**:携带显式会话标识的请求(`prompt_cache_key`/`session_id`/`conversation_id`、Anthropic `metadata.user_id`,或 `X-Cyrene-Session-ID` 头)在多轮对话中钉住同一账号,保证上游前缀缓存高命中,长会话不再逐轮全价重付 prompt token;绑定账号进入冷却、模型锁或配额上限时无缝迁移并重绑,故障转移与配额语义零改动。跨会话仍按优先级等权均衡;无会话标识的请求完全不受影响——刻意不以消息内容猜测会话,避免无关对话被误钉同一账号。
- **全路径账号级容灾统一**:Anthropic Messages 原生直通与 Combo 步骤现与聊天管线共享同账号换号语义——账号级故障(429/配额/5xx/网络)自动改试下一账号,Combo 会先耗尽同模型全部账号再降级到下一模型,请求级 4xx 仍立即跳模型;单账号被限流不再直接打穿到客户端,也不再误伤健康模型的轮换计数。

### Changed
- **历史兼容垫片彻底移除**：登录口令校验严格化 Argon2id（删除旧 HMAC 回退与就地升级分支，现库已全量 Argon2id 核实）；`organization_name` 蛇形键的双读与 CAS 条件一并拆除（现行写入方唯一使用驼峰键且现库零命中）；前端废弃 IndexedDB 库的一次性清理逻辑随批次退役。
- **KV 模型别名层整体拆除（命名统一规范全名）**：删除 `ResolveModel` 的别名解析层级、`/v1/models` 别名陈列、`/api/models/alias` 三条管理路由与前端悬空接线（现库存量 0 行、控制台无入口）；客户端点名与用量统计自此只有一套名字——`provider/model` 全名，提供商短别名维持既有"仅输入糖、入口即规范化"契约不扩大。

### Fixed
- **Qoder 与 CodeBuddy (Intl) 测试连接 404 误报**：Qoder OAuth 设备令牌改为沿用真实聊天链路的 COSY 签名探测模型列表端点，不再在 SSE 聊天地址后拼接不存在的路径；CodeBuddy Intl 改探与模型同步同源的 `/v3/config` 账户配置端点。
- **提供商详情页顶部开关改为组级批量控制**：一键同时启用或停用该提供商名下全部账号，顶部徽标按全启用/部分启用/全停用三态显示，消除多账号场景下仅影响单条连接的歧义。
- **"限流冷却中"徽标到期不灭**：账号行徽标改为与后端调度一致的"截止时间晚于当前时刻"判据并随时钟自动熄灭；此前只要字符串残留（未成功调用过或未点重置冷却）就永久显示，误导为账号仍在轮换隔离。
- **上游客户端指纹版本升级**：CodeBuddy CLI/IDE 指纹对齐官方 `2.177.1`（原 `2.108.1` 落后约 70 个 minor），Qoder CLI 请求 UA 升至 `qodercli/1.1.80`，降低陈旧客户端指纹触发上游风控误判的概率。
- **Embeddings 端点鉴权收口**：`/v1/embeddings` 统一走 transport 与 `ResolveCredentials` 注入并支持令牌预刷新;此前 OAuth 型账号会携带空 Authorization 裸奔上游。
- **RTK 当前轮报错保护扩列**：活跃轮工具输出的失败识别从 `error:`/traceback/`exit code 1` 扩展至 `panic:`、`fatal:`、任意非零 `exit status/code`、`command not found`、`permission denied`、`core dumped`、pytest `FAILED` 等形态——超限的当前轮失败输出不再被中段截断;设置页 RTK 提示同步披露当前轮/历史轮双阈值真实行为,不再以"无损"概括截断。
- **代理池语义真实化**：`强制代理` 开关落地为"永不直连"——强制池只要存在(即使已停用),经代理池出站的全部请求(聊天/组合/直通/嵌入/模型同步/用量/自更新)在无可用代理时将显式失败而非静默回落直连,删除该池即恢复直连;OAuth 令牌交换与 Qoder 签名链沿用独立直连客户端,不在池保证范围内。代理类型由 URL scheme 自动派生(SOCKS5 池不再误标 http);移除零消费方的"排除地址"字段与永不生效的"绑定提供商"删除守卫,相关文案全部改写为与真实行为一致。

## [1.8.0] - 2026-10-27

### Added
- **同账号微退避重试（In-place Micro-Retry）与 KV Cache 保护**：在单模型路径中引入 200ms 短延时原地重试，对瞬态网络故障或 5xx 优先同凭证重试，避免过早跨账号轮替击穿数十万 Token 的上游 KV Cache。
- **Prompt 级内联指令（In-turn Directives）无痕解析**：支持在对话末尾用户消息中内联指令（如 `@cg-model:openai/gpt-4o`、`@cg-effort:high`、`@ocr-effort-up`、`@ocr-effort-down`），网关自动提取并剥离指令文本，动态重载当轮模型与思考深度。
- **OpenAI 双鉴权（Dual-Auth）与 Codex 提供商彻底整合**：将独立的 `codex` 移出注册表，由 `openai` 提供商统一承接 API Key 直连与 ChatGPT/Codex responses 官方 OAuth，根据授权类型自动分流。
- **Tool Result 多模态图像转换支持**：`openAIToClaude` 工具调用结果支持嵌套 `image_url` 与 Base64 图像块，对齐 Claude 官方多模态工具输入规范。

### Fixed
- **API Key 提取与严格鉴权模式兼容性修复**：修复 `ExtractAPIKey` 对带有首尾空白或大小写 `bearer` 前缀的 Bearer Header 解析失败问题，统一返回标准 OpenAI 格式的鉴权错误体。
- **免密模式下前端控制台获取 `/v1/models` 被误拦截**：支持同源（`Sec-Fetch-Site: same-origin`）请求在未开启强制登录时免鉴权拉取模型列表。
- **Combo 模型非终态请求级 4xx 错误容灾流转**：当组合内前序模型遇到请求级错误（如上下文超长）时，自动尝试下一个可用模型而非直接向客户端返回失败。
- **Antigravity 客户端指纹对齐**：更新 User-Agent 指纹至 `antigravity/hub/2.24.0 darwin/arm64`。

## [1.7.7] - 2026-10-26

### Changed
- **设置面板重构为即时无感自动保存（Auto-Save）**：移除本地临时草稿状态（`local()`）、脏检查（`dirty()`）、切页弹窗确认与底部浮动保存条。所有开关与下拉配置变动即时通过 `PATCH /api/settings` 持久化，数字输入框经 400ms 防抖自动提交；在页面右上角提供轻量级的已保存脉冲指示。
- **后端配置缓存失效精细化**：`handlePutSettings` 与 `handlePatchSettings` 原先无条件清空所有响应缓存，现精细化为仅当影响模型输出或缓存策略的字段（如 `RTK`、`Caveman`、`AutoPromptCache`、`ResponseCache*`、`TokenSaverExclude`）发生实际变更时才触发 `Cache.Clear()`，避免修改 RPM 等元数据时误清空生产热点缓存。
- **升级 Go 运行时与核心依赖**：升级 Go 编译器与运行时工具链至 `go1.27.3`；依赖 `modernc.org/sqlite` 升级至 `v1.61.0`（包含 `libc v1.79.0`、`go-strftime v1.1.0`）、`github.com/prometheus/common` 升级至 `v0.72.1`。

### Fixed
- **Prometheus `/metrics` 端点公网越权暴露加固**：通过 `middleware.MetricsAuth` 实施安全管控，本机回环自由抓取，外部公网访问强制要求控制台有效 Session 或 Bearer AuthSecret，杜绝内部运行指标、模型名与用量计数外泄。
- **上游错误日志镜像至 Web 日志流的敏感数据脱敏**：在 `BroadcastLogHandler` 中引入 `sanitizeLogAttr`，对入库广播的 `attrs` 中包含 token、secret、password、authorization 等敏感属性自动打码脱敏，并对超过 1024 字符的异常长文本自动截断，防止上游回显的用户提示词或内部诊断溢出至前端日志面板。
- **RTK 对 OpenAI 与 Gemini 工具输出的报错保护增强**：在 `internal/rtk/rtk.go` 中引入 `isToolOutputError`，统一识别各协议中包含 `error:`、`Traceback`、`Exception`、`exit code 1` 等报错堆栈的工具输出，在当前活跃轮次中 100% 保留不截断，确保智能体能获得完整的报错排查上下文。
- **Antigravity 单模型白名单 `TokenSaverExclude` 匹配修复**：此前 Antigravity 请求未在 `innerRequest` 中透传 `model` 字段，导致单模型白名单排除规则失效。现已在 TokenSaver 过滤前补充模型 ID 传递。
- **Anthropic 原生直通请求（`/v1/messages`）遗漏 TokenSaver 与 RTK 压缩管线**：`handleMessages` 原先仅对 `handleMessagesViaChat` 转发路径生效 TokenSaver，原生 Anthropic 直通请求未调用 `applyTokenSaver`，导致通过 Claude 官方端点调用的会话无法享受 RTK 工具压缩与 Terse 提示词注入。现已补齐调用。
- **RTK 对 Gemini `functionResponse` 仅匹配 `content` 键、忽略 `result` 键**：Antigravity 等转换器生成的工具响应结构为 `{"result": ...}`，此前未被压缩。现已扩展匹配 `resp["result"]` 字段。
- **公网/隧道下保存设置误报“cannot disable login requirement”阻断保存**：后端防降级校验原先写成了 `if !settings.RequireLogin && IsPublicWANRequest(r)`，当数据库中历史初始状态 `RequireLogin` 为 `false` 且用户经 Cloudflare 隧道访问时，前端保存任何设置（如开启 API Key 鉴权）都会无辜触发该拦截。现修复后端为仅在“原先开启且尝试关闭”时拦截（`current.RequireLogin && !updated.RequireLogin`），保留 Localhost 免密与公网安全约束的同时，支持公网正常修改其它系统设置。
- **Anthropic 协议适配端点（`/v1/messages`）转发非 Anthropic 供应商时轮询计数器步进两次导致多账号负载不均衡**：`handleMessages` 原先在委托给 `handleMessagesViaChat` 之前先调用了 `selectAvailableConnection` 推进了一次轮询游标；随后在 `handleSingleModelChat` 中又推进了一次。对于 2 个相同优先级的账号（如 Antigravity），每次请求游标增加 2，模 2 结果恒等于 0，导致流量 100% 压在第一个账号上，第二账号始终 0 消耗。现改为在 `handleMessages` 前期直接基于供应商特征（非 `anthropic` APIType 或 Qoder / Antigravity 等专用协议）委托，避免二次选择凭证。
- **Antigravity 消息转换对空文本生成空 text part 导致 Vertex 400 报错**：`convertOpenAIToGeminiContents` 原先无条件构造 `[]map[string]any{{"text": text}}`。当 assistant 轮次仅包含 thinking 或 tool_calls 时，`text` 为空字符串，下游 Vertex 判定为缺少字段并返回 `messages.N.content.0.text.text: Field required` (HTTP 400)。现改为仅在 `text != ""` 时追加 text part，system 轮次同步增加非空检查。
- **代理池配置接受无效 URL 导致运行时拨号失败**：`handleCreateProxyPool` 与 `handleUpdateProxyPool` 原先仅校验字符串非空，未检查 scheme 与主机端口合法性。现新增 `provider.ValidateProxyURL`，创建和更新时对 scheme（仅允许 http/https/socks5/socks5h）及 endpoint 格式进行校验，非法 URL 返回 400。

## [1.7.6] - 2026-10-23

### Fixed
- **测试数据竞争**：`handleUpdateProvider` 等处以 `go s.syncConnectionModels(...)` 起后台目录同步，goroutine 会活过测试函数，在下一个测试改写 `provider.Registry` 时并发读该 map，`go test -race` 偶发失败。现统一经 `Server.goBackground` 登记，测试清理阶段 `waitBackground` 等待其结束。

## [1.7.5] - 2026-10-23

### Fixed
- **账号额度耗尽不会切到下一个账号，客户端直接失败**：单模型路径（`handleSingleModelChat`）选完连接只发一次请求，上游报错就直接回给客户端，从不重试其它账号——`provider.ExecuteAttempt` 的 `ShouldFallback` 分类器早已存在却没有任何调用方。现改为在连接池内循环重试：每次失败按 `CheckFallbackError` 判定，账号级失败（额度耗尽、限流、传输错误、缺凭据）换下一个账号，请求级 4xx（上下文超长、参数错误）立即返回不扩散。Qoder 与 Antigravity 两个专用处理器改为返回 `retryable` 而非直接写错误体。
- **额度耗尽只冷却 30 秒，等于没生效**：错误文本规则只有 `quota exceeded` 一条，Antigravity 实际返回 `RESOURCE_EXHAUSTED` / `RATE_LIMIT_EXCEEDED`，CodeBuddy 返回 `usage limit`，全部落到默认的 30 秒瞬时冷却，账号几秒后又回到轮转里继续失败。现新增 `CooldownQuota = 15m` 并优先匹配真实配额耗尽文案（`resource_exhausted`、`ratelimit_exceeded`、`rate_limit_exceeded`、`usage limit`、`insufficient balance/credit`、`daily/weekly/5-hour limit`）；普通 `rate limit` 仍走 2s 起的指数退避，避免把瞬时限流误判成额度耗尽。
- **上游忽略 `stream:true` 时流式请求丢答案**：客户端要流式但上游回普通 JSON 时，`proxyResponse` 按 `Content-Type` 判定仍走 `proxyStreaming`，把 JSON 当 SSE 解析，最终吐出 `upstream stream ended before completion: EOF`，上游完整回答被丢弃。现新增 `streamFromJSONResponse`，把非 SSE 响应合成为单帧 chunk + usage 帧 + `[DONE]`，三条适配端点都能拿到内容。
- **非流式 Qoder 排队必然 524**：注释帧保活只在 `req.Stream` 为真时生效，非流式请求排队期间零字节输出，Cloudflare 100 秒后返回 524。现非流式路径遇到 `10605` 立即返回 `503` 并带 `Retry-After`，让客户端自行重试而不是空等到边缘超时。10 分钟 / 40 次预算对流式路径保持不变。
- **Gemini 端点把 `:countTokens`、`:embedContent` 当生成请求转发**：两者被 `handleGeminiGenerateContent` 统一送进生成链路，返回 `candidates` 而非 `totalTokens` / embeddings，SDK 无法解析。现按 action 分流：`countTokens` 走本地估算返回 `{"totalTokens":N}`，`embedContent` / `batchEmbedContents` 转 `/v1/embeddings` 后转回 Gemini 形状，未知 action 返回 400。
- **SSE 单行超限导致流静默中断**：`/v1/messages` 原生透传、Qoder 流式与非流式三处 `bufio.Scanner` 上限 1MB，超大 tool 参数或 reasoning 帧会触发 `token too long`，循环静默结束，客户端只看到流突然断开。上限提至 8MB（`maxSSELineBytes`），且 scanner 报错时补发 `event: error` 终止帧。
- **`/v1/messages` 上游错误缺少可操作提示**：与 `/v1/chat/completions` 不一致，现统一经 `wrapErrorWithHint` 附加 `hint` 字段。
- **Qoder 排队期间经协议适配端点调用被 Cloudflare 判 524**：`handleQoderChat` 在排队等待时每秒写 `: ping` 注释帧保活，但 `/v1/responses`、`/v1/messages`、`/v1beta/models/*`（Gemini）三个适配器只解析 `data:` 行，注释帧被直接丢弃且不 flush，下游 100 秒收不到任何字节，边缘返回 524。Antigravity 流式转发同样丢弃注释帧。现统一经 `forwardSSEComment` 原样转发注释帧并立即 flush（自动补终止空行），四处流式路径的响应头也改为写出即 flush。
- **同优先级账号并不负载均衡，流量全压在第一个账号**：`SelectCredentialWithQuota` 只按 OAuth 优先做稳定排序后取首个可用连接，同优先级时列表顺序固定，导致同池第二个账号几乎零消耗（表现为一个账号 100%、另一个 0%）。现改为按优先级分层，仅在最高可用层内做进程内轮询，同层多账号按请求均摊；某层全部冷却/配额耗尽时自动落到下一层。

## [1.7.4] - 2026-10-21

### Performance
- **用量面板 SSE 刷新合并（每事件 4 个请求 → 每秒最多 4 个）**：一个请求会发出 accepted → routing → streaming → completed 多个事件，每个事件都触发 `loadRequestDetails` 加 3 个 `/api/usage` 调用，繁忙时整页每秒重渲染数十次。现合并为 1 秒一次，标签页隐藏时跳过，切回前台立即补刷。
- **用量统计聚合 2 秒 TTL 缓存**：`/api/usage/stats` 每次都要扫 `usageHistory` 并解析多维聚合，多开面板即多份重复计算。按周期缓存序列化结果，响应头 `X-Cyrene-Cache: hit` 可验证。
- **非详情页不再刷新明细表**：概览页不渲染请求明细，原实现仍在刷新；现仅在详情页且停留在第一页时刷新，切回详情页主动拉取以免看到陈旧数据。
- **实时事件按 `requestId` 去重**：同一请求的多个生命周期阶段原本各占一行，现原地更新，减少 DOM 行数。
- **日志行格式化移至入库时**：300 行每次刷新都重跑 `toLocaleTimeString` 与 attrs 拼接，是刷新时的主要开销。现于入库时计算一次。
- **日志页后台暂停渲染**：标签页隐藏时不再每 100ms 重建列表，改为回到前台一次性补刷，并给待渲染缓冲加上限。
- **日志环形缓冲加固**：单锁内完成广播（原实现解锁后重新加读锁，存在 records 与 subs 不一致窗口）；订阅者积压时保留最新而非丢弃（日志尾部只有追到当前才有价值）；淘汰改为原地 `copy` 避免每次重分配。
- **messages 透传流跳过冗余 JSON 解析**：每条 SSE 行原本完整解析两次，其中 usage 提取对最常见的 `content_block_delta` 毫无收获。现以字节扫描门控，长流下每行省一次完整 unmarshal；行输出改用 `w.Write` 避免格式解析。
- **请求体按 `Content-Length` 预分配**：新增 `readRequestBody`，避免 `io.ReadAll` 对多 MB 会话反复扩容拷贝。长度仅作提示，chunked、虚假长度、超限声明均回退到逐字节读到 EOF。

### Fixed
- **日志页启动窗口丢日志**：原实现先取历史再建 SSE，中间产生的日志完全丢失。现先订阅后取历史，按 `时间|级别|消息` 去重合并。
- **日志 SSE 心跳定时器泄漏**：循环内 `time.After` 每轮新建定时器且到期前无法回收，日志密集时每行泄漏一个；改用复用的 `time.Ticker`，与用量流一致。
- **日志自动滚动打断阅读**：原为需手动开关的模式，上翻历史时新日志仍把视图拽到底部。现由滚动位置驱动，上翻自动暂停、回到底部自动恢复。
- **实时事件列表徽章错位**：模型 ID 长短不一导致状态徽章与延迟漂移。改为固定列宽 grid，模型名是唯一弹性轨道。

### Changed
- **`chat.go` 按职责拆分（2291 → 939 行）**：拆出 `chat_combo.go`、`chat_auth.go`、`chat_tokensaver.go`、`chat_usage.go`、`chat_messages.go`、`chat_embeddings.go`。函数数量与拆分前完全一致。
- **`server.go` 按资源拆分（1956 → 395 行）**：拆出 `settings.go`、`providers.go`、`combos.go`、`apikeys.go`、`proxypools.go`、`models.go`。

### Known Limitations
- **Cloudflare Quick Tunnel 下 SSE 仍不可用**：实测 8KB 预填充发送完毕后 6 秒仍收不到首字节（`gotFirstChunk: false`），该模式对 `text/event-stream` 为整包缓冲而非阈值缓冲，任何预填充量都无法击穿。需改用 Named Tunnel、DNS Only 或内网直连。API 调用不受影响。

## [1.7.3] - 2026-10-21

### Fixed
- **大请求体上传被 30 秒读超时截断（ReadTimeout）**：`ReadTimeout` 覆盖整个请求体读取，经 Cloudflare 隧道上传 1.6MB 会话（1063 条消息 + 14 个 tools）必然超过 30 秒，客户端收到 `400 failed to read request body`。读超时放宽至 5 分钟，`ReadHeaderTimeout` 仍约束 Slowloris，`MaxBytesReader` 仍限制体积。
- **长流被 5 分钟写超时截断（WriteTimeout）**：排队数分钟后才开始生成的长请求会撞上固定的写超时。改为不设绝对上限，改由 `NewStallTimeoutReader` 按无数据静默判定，避免误杀正常长流。
- **Qoder 排队预算与上游节拍不匹配**：上游 `retryAfterSeconds=30`，而预算仅 120 秒，20 次重试上限永远无法达到，第 4 次等待后即放弃。预算提升至 10 分钟、上限 40 次。
- **演练场吞掉流中错误帧（`event: error`）**：SSE 读取只解析 `data:` 行，忽略 `event:` 名称，排队超时等中途失败被静默丢弃，界面表现为长时间等待后空白。现正确识别错误事件并抛出，JSON 解析失败也不再掩盖该错误。

## [1.7.2] - 2026-10-20

### Fixed
- **Qoder 上游排队全自动透明代排（In-Stream Queue Polling）**：修正 1.7.1 中排队帧被静默跳过后上游断连导致的 502 空流。现精准提取 `10605` / `isQueued` 的 `retryAfterSeconds` 与队列位置，保持下游长连接并周期性注入 SSE 保活注释帧，原地透明轮询至出字，每次重试刷新 `request_id` 规避 103 Duplicate。
- **SSE 实时流穿透反向代理缓冲（8KB 分块预填充）**：实时用量拓扑与系统日志 SSE 握手升级为 8KB 注释帧分块冲刷，击穿 Cloudflare Tunnel / Nginx 的 4-8KB 写缓冲阈值，修复公网域名下 EventStream 空白挂起、界面不实时刷新的问题。

### Removed
- **移除独立数据迁移工具（`cyrene-migrate-*`）**：提供商 ID 规范化自 `v1.5.0` 起已完成，该一次性工具不再有使用场景。Release 资产由 12 个精简为 6 个纯网关二进制，`scripts/` 源码与相关文档一并清理。

## [1.7.1] - 2026-10-20

### Fixed
- **Qoder 上游排队控制帧穿透与防误杀（isQueued Bypass）**：精准识别并安全跳过 Qoder `isQueued: true`（错误码 10605）排队等待握手信封，解绑非欠费误判，保障高峰期排队后正常接收流式生成结果。
- **上游动态倍率与限免自动感知（CodeBuddy & OpenRouter）**：彻底摒弃静态猜测表，直连解析 CodeBuddy `credits` 字段（如 `x0.79 credits`、`x3.31`）与 `modelPromotions` 活动折扣，并联动识别 OpenRouter `pricing.prompt == 0`，全自动呈现 `Free` 与价格乘数。
- **Combo 零有效内容假成功自动容灾（Zero-Content Fallback）**：针对上游异常返回 HTTP 200 但内容为空且无工具调用的假死响应（PR #4750 经验），自动平滑触发 Fallback 切换至候补模型，彻底杜绝空白回答。
- **Google Gemini 4 (Argon) 协议参数清洗与工具响应末尾定序**：针对 Gemini 4 自动剥离外部采样参数（`temperature`/`top_p`）防范 400 报错，并在多轮用户消息合并中保障 `functionResponse` 置于末尾。

## [1.7.0] - 2026-10-16

### Added
- **轮次感知智能令牌瘦身（Turn-Aware Tool Slimming）**：升级 RTK 压缩引擎，全量保护最新活跃轮次以确保 Agent 完整读取代码与报错，对前序过期轮次实施安全折叠与摘要，并提供 `X-Cyrene-Tool-Slimmer` 动态请求头。
- **Anthropic 官方规范 Token 计数端点（count_tokens）**：提供 `POST /v1/messages/count_tokens` 原生接口，支持本地多语言 BPE 快速分词估算与官方上游透明转发，并集成 SSRF 安全防护。
- **Combo 组合路由多维智能选路**：新增成本优先（`cost-first`）与时延感知（`latency-first`）调度策略，支持按模型价格因子调度廉价节点及基于 EWMA 滑动窗口与动态故障惩罚自适应选路。
- **Anthropic 提示词缓存自动打点（Auto Prompt Caching）**：在转发 Anthropic/DeepSeek 请求时自动在 System Prompt、工具集与前序轮次注入 `ephemeral` 缓存断点，强行激活 90% 输入费用打折并严格约束 4 个标记上限。
- **演练场思考过程独立解构与折叠展示**：解构并分离 `reasoning_content` 与回答正文，以独立折叠卡片实时流式呈现思考链路，杜绝思考内容污染回答与后续上下文。
- **用量详情与拓扑实时流式联动（Real-Time SSE Sync）**：用量明细与拓扑图全量接入 SSE 事件驱动自动刷新，消除请求结束或失败后界面滞后或需手动刷新的体验问题。
- **多色谱贯通激光动效（Chromatic Spectral Laser）**：重构拓扑能量通路为单线多色阶贯通导管、白热核心丝与多级彩色光子波束，带来极具质感的实时传输流动感知。

### Fixed
- **CodeBuddy 会话渠道校验合规补齐（X-Conversation-* Headers）**：自动提取与规范化会话标识（`session_id`、`prompt_cache_key`），注入渠道验证所需的 `X-Conversation-Id` 与 `X-Conversation-Request-Id`，修复 11128 鉴权校验失败拦截。

## [1.6.1] - 2026-10-16

### Fixed
- **上下游链路长流防截断与超时重构**：解除流式长连接的硬性总时长 Client.Timeout，引入每分块 5 分钟空闲停滞检测（Stall Timeout）并规范 `no-cache, no-transform` 响应头，彻底消除超长思考模型（o1/o3-mini/R1/Claude 3.7）在 3~5 分钟被误杀截断的问题。
- **Claude 思考流保真与开源模型 `<think>` 标签解构**：补齐 `translateClaude` 与非流式中的 `thinking_delta` 映射，消除思考过程丢失；引入流式标签状态机（`ThinkTagState`）自动将开源模型内嵌的 `<think>` 标签解构为标准思考块，防止提示词污染。
- **Antigravity 媒体聚合异常透传**：为图片生成流式聚合补齐 HTTP 状态码拦截与双格式 Candidate 兼容，消除失败时静默下发空数据的假成功假象。
- **多模态媒体模型注册表多退少补**：全面更新生图、语音合成、语音识别、视频生成与向量模型目录，剔除废弃与未适配占位，补齐 Google Imagen 3、FLUX 1.1 Pro、DALL·E 3、Groq Whisper Turbo 与 ElevenLabs Flash 等官方主力模型规格。
- **媒体搜索与抓取提供商智能推断**：支持自动从 `model` 参数前缀推断检索/抓取 Provider（如 `model: "tavily"` 或 `model: "brave-search"`），无缝兼容限制传参格式的第三方 Agent 框架。

## [1.6.0] - 2026-10-16

### Security
- **控制台严格 CSP 隔离与容器最小特权加固**：针对管理页面实施细粒度内容安全策略并外置引导脚本；Docker 默认启用只读系统与特权剥离（cap_drop: ALL），并约束 Argon2 哈希解密资源上限防范 DoS。

### Added
- **端到端请求链路追踪与有序事件推送**：贯通网关生成之 `X-Cyrene-Request-ID` 与 `sequence` 序列号至全链路生命周期；心跳改用单一定时器降低内存开销并防止长连接空闲断流。
- **网关拓扑均布椭圆环与 S 形旋涡连线**：重构拓扑排布为等角自适应椭圆环，配合 1.3 倍摆尾的三次贝塞尔旋转等变 S 曲线，大幅提升连线对称美感并支持容器动态视窗适配。

### Fixed
- **Google Gemini 与 Antigravity 工具参数清洗**：自动将联合类型数组展平成标量并剥离不支持的 Schema 属性，杜绝 Protobuf 解析器 HTTP 400 报错。
- **Qoder 隐式额度耗尽熔断与指数退避**：精准识别 HTTP 200 SSE 流内嵌的 403 额度用尽错误，自动持久化健康状态并触发冷却退避，阻断无效轮询。

## [1.5.1] - 2026-10-10

### Fixed
- **Claude 5.x 自适应思考与双向深度保真**：严格校准 Claude 5.x 主版本识别，防止 3.5 模型被误触发；支持 `output_config.effort` 与双向往返映射，修复显式禁用推理时误删温度参数。
- **Gemini Schema 清洗与图片模型扩展**：工具 Schema 自动过滤 `errorMessage` 关键字；图像目录加入 `gemini-nano-banana-2.1`。
- **控制台交互防抖与多语言体验修复**：统一网关端点全量国际化，复制状态容器锁定宽度与平滑过渡消除 CLS 抖动，并同步首屏 `html` 语言属性。

## [1.5.0] - 2026-10-09

### Security
- **鉴权与密钥生命周期 Fail-Closed 防护**：Settings 异常时阻断开放网关降级并返回 503，强制校验 HMAC 密钥长度（>=32 字节）并实施原子写入。
- **脱敏备份全链路闭环与凭据保护**：脱敏备份彻底擦除代理 URL 用户凭证、敏感 KV 项、用量元数据及请求明细载荷；合并导入保护库内已有真实凭据。

### Added
- **多账户连接优先级与模型倍率调度**：支持同级负载均衡与跨级故障转移，用量统计透传价格倍率并支持动态配额解析。
- **循环防御门禁全局可控（LoopGuard）**：支持全链路开关循环防御，在保持请求结构完整的同时防御多轮循环死锁。

### Changed
- **区域型提供商规范统一**：拆分 Qoder 国际版与国内版独立生命周期，收口别名解析为规范 Provider ID。

### Fixed
- **上游提供商连接写入校验**：创建与更新上游连接时严格拦截未知 `authType`，防止脏数据入库。
- **前端测试多实例警告消除**：状态存储导出测试重置钩子，彻底消除 Solid 多实例重复加载警告。

## [1.4.0] - 2026-09-23

### Added
- **动态模型目录同步与 SQLite 本地持久化**：深度接入 `models.dev` 3660+ 权威模型库并于网关冷启动预热，模型规格多级自适应探测且离线 0 延时兜底。
- **Qoder 协议完整代理与非流式聚合**：支持 Qoder COSY 签名鉴权、双向流式 SSE 信封解包与非流式调用自聚合，原生兼容 OpenAI 客户端交互。
- **全链路用量追踪与请求明细贯通**：端到端捕获 Token 消耗、耗时、成本与双向提示词，支持取消状态捕获与客户端连接感知。

### Changed
- **静态模型目录重构与全面瘦身**：彻底剔除虚构臆测与历史遗留模型，兜底目录精准收敛至近两年各主流厂商官方现役主力系列。
- **全站严格国际化与文案统一对齐**：全量覆盖中英文本地化，消除全部硬编码字符串并通过 `NestedKeyOf` 静态类型约束。
- **设计系统现代性与布局防抖升级**：全站应用 Tailwind CSS v4 现代化质感调优，锁定滚动容器水平内边距以彻底消除布局抖动与焦点环裁剪。

## [1.3.0] - 2026-09-21

### Added
- **Google Gemini 入站协议全栈兼容**：全面开放 `/v1beta/models/...` 与 `/v1/models/...` REST/SDK 端点，支持多轮对话、流式增量、多工具调用与思考链互转。
- **演练场多协议矩阵与多语言代码生成**：支持在 WebUI 演练场中自由切换 Chat、Responses、Messages、Gemini 四大协议，并支持导出 cURL、Python 与 Node.js 客户端代码。
- **强制流式模型非流式工具调用自动聚合**：彻底攻克 OpenAI Codex 等 `ForceStream` 专属模型在非流式调用下丢失 `tool_calls` 的问题，完整保真工具名与参数。

### Changed
- **有状态跨协议流式状态机（SSETranslator）重构**：统一管理 Anthropic、Gemini、Responses 和 OpenAI 间的流式生命周期、工具索引分配与异常流快速失败。
- **OpenAI Responses API 双向规范深度对齐**：全面接入 `response.completed` 等标准终态事件与 `fc_` 规范前缀，实现 Token 详情与结构化参数无缝流转。
- **模型组合（Combo）全协议上游打通与装配收口**：收口全站上游请求预处理，模型组合全面支持路由至 Claude、Gemini、Codex 等异构提供商。

### Security
- **代理池与出站 SSRF 校验加固**：`SafeHTTPClient` 适配环境代理白名单机制，并阻断对伪造内部路由头的越权注入。

## [1.2.4] - 2026-09-20

### Fixed
- **Antigravity 地域与网络限制根治**：彻底剥离诱发 Google 判定为受限 Cloud Shell 容器的 `X-Goog-Api-Client` 脏头，规范透传会话标识（`sessionId`），彻底解决 `User location is not supported` 阻断。
- **Responses API 双向流式转换加固**：重构工具调用索引跟踪为状态化精准映射，消除并行函数调用与图文混排下的索引漂移及 `finish_reason` 丢失。

### Added
- **无头服务器 OAuth 手动回调粘贴模式**：针对 Antigravity 官方 Client ID 严格限定本地回环回调的特性，新增浏览器地址栏完整回调 URL/Code 手工直粘与前端解析换票机制，保障远程 VPS 部署无障碍授权。
- **Anthropic Messages 协议全格式兼容增强**：补齐非流式与流式数据行提取防御性兼容，保障任意客户端向各上游模型无缝调用。

## [1.2.3] - 2026-09-18

### Security
- **外网智能识别与登录自适应防护**：智能探测客户端 IP 与请求 Host，非局域网/本机访问时默认强制开启管理面板登录，杜绝远程未授权接管；支持 `-admin-password` 参数或安全随机密码首启。

### Fixed
- **管理会话拦截与死锁修复**：修复未配置密码时 401 拦截导致的登录弹窗失效，更新密码后即时签发会话凭据并支持动态引导初始化。
- **全站模型友好展示名双显**：用量明细、实时请求流、钻取详情与模型组合全量支持「友好名称 + 原始 ID」双显与智能兜底。

### Added
- **端点当前访问感知**：首页统一接入端点动态感知当前请求 Host 与协议头，并标明「当前访问」状态。

### Refactored
- **网络层国际化与死键清理**：API 与网络拦截层全量接入 Strict i18n 规范，彻底消除硬编码字符串并物理清理 22 个无引用孤立死键。

## [1.2.2] - 2026-09-17
### Added
- **模型静态目录全厂商 2026 对齐**：依据 `models.dev` 权威数据库，全面增补与对齐 OpenAI（含 GPT-6 Astra、GPT-OSS 系列）、xAI Grok（含 4.20、4.6、4.2-Fast、Grok Build）、通义千问 Qwen 3.8 全系、Mistral Large 3/Small 4、Meta Llama 4、Cohere Command A+、Perplexity Sonar、Amazon Nova、百度文心 ERNIE 5.x、字节跳动 Seed 2.0、小米 MiMo、阶跃星辰 Step 等主流现役模型。
- **Antigravity 周度与共享配额支持**：支持 `retrieveUserQuotaSummary` 提取 5 小时与每周额度窗口，合并 Claude 与 GPT 共享配额池。

### Fixed
- **Qoder 模型来源透传修复**：完整透传 `model_config.source` 至请求头 `X-Model-Source`，消除退回兜底值。
- **Antigravity 动态模型自适应命名**：自动格式化 `gemini-3.7-flash-tiered` 等自适应端点展示名，并淘汰清理过期实验模型。

## [1.2.0] - 2026-09-17

### Added
- **OpenCode 双端点适配**：新增 `opencode` 与 `opencode-go`（Zen）接入支持及免密模型目录。
- **系统状态与在线运维**：支持系统实时指标监控、SQLite WAL Checkpoint/VACUUM 以及在线平滑重启与热升级。

### Fixed
- **OpenCode 客户端指纹加固**：对齐规范化 UA 及 30 位会话/请求 ID，消除免费档 403 阻断。
- **演练场（Playground）工作台重构**：固定视口布局防抖动，优化空状态排版与参数面板联动。
- **用量看板与容器防抖**：修复 Token 趋势柱悬浮抖动（CLS），补齐滚动容器呼吸内边距。

### Refactored
- **凭据与模型级路由收口**：统一由 `provider.ResolveCredentials` 管理免密与付费路由，清理散落逻辑。

## [1.1.0] - 2026-09-16

### Security
- **OAuth 出站流 SSRF 防护增强**：统一经 SafeHTTPClient 代理校验，阻断私网与元数据探测。

### Added
- **`-dashboard` 本地开发模式**：支持直接挂载静态目录进行热开发，并规范化结构化 CLI 帮助文案。

### Refactored
- **核心算法与工具函数收口**：统一 Base64URL、PKCE、SSE 解析及 UUID 生成；规范前端统一图标库与剪贴板工具。

### Testing
- **配置契约测试**：引入 CLI 单/双横杠参数解析契约测试，清理冗余测试辅助逻辑。

## [1.0.0] - 2026-09-15

### Security
- **DNS Rebinding 与本地跨域隔离（P0）**：引入可信回环校验，防范跨域劫持；实施全链路 SSRF 与暴力破解防护。

### Added
- **主流模型协议深度兼容**：支持 Claude Code 1M 标记清洗、Codex 工具正则过滤及并行工具结果自动聚合。
- **高性能响应缓存与多模态支持**：无锁 LRU 缓存零延迟回放；内置 Prometheus 指标端点与多阶段 Docker 容器化。

### Changed
- **统一能力标签与提供商市场重构**：打通多模态媒体与文本提供商统一市场，接入 Google Antigravity 深度协议。
- **架构极致瘦身**：移除边缘非核心模块，精简净削减 3,500+ 行代码。

### Fixed
- **全站视觉与稳定性治理**：统一空状态组件与暗色毛玻璃规范，修复面板白屏（P0）与定时器内存泄漏。

[1.8.6]: https://github.com/arisvia/cyrene-gateway/compare/v1.8.5...v1.8.6
[1.8.5]: https://github.com/arisvia/cyrene-gateway/compare/v1.8.4...v1.8.5
[1.8.4]: https://github.com/arisvia/cyrene-gateway/compare/v1.8.3...v1.8.4
[1.8.3]: https://github.com/arisvia/cyrene-gateway/compare/v1.8.2...v1.8.3
[1.8.2]: https://github.com/arisvia/cyrene-gateway/compare/v1.8.0...v1.8.2
[1.8.0]: https://github.com/arisvia/cyrene-gateway/compare/v1.7.7...v1.8.0
[1.7.7]: https://github.com/arisvia/cyrene-gateway/compare/v1.7.6...v1.7.7
[1.7.6]: https://github.com/arisvia/cyrene-gateway/compare/v1.7.5...v1.7.6
[1.7.5]: https://github.com/arisvia/cyrene-gateway/compare/v1.7.4...v1.7.5
[1.7.4]: https://github.com/arisvia/cyrene-gateway/compare/v1.7.3...v1.7.4
[1.7.3]: https://github.com/arisvia/cyrene-gateway/compare/v1.7.2...v1.7.3
[1.7.2]: https://github.com/arisvia/cyrene-gateway/compare/v1.7.1...v1.7.2
[1.7.1]: https://github.com/arisvia/cyrene-gateway/compare/v1.7.0...v1.7.1
[1.7.0]: https://github.com/arisvia/cyrene-gateway/compare/v1.6.1...v1.7.0
[1.6.1]: https://github.com/arisvia/cyrene-gateway/compare/v1.6.0...v1.6.1
[1.6.0]: https://github.com/arisvia/cyrene-gateway/compare/v1.5.1...v1.6.0
[1.5.1]: https://github.com/arisvia/cyrene-gateway/compare/v1.5.0...v1.5.1
[1.5.0]: https://github.com/arisvia/cyrene-gateway/compare/v1.4.0...v1.5.0
[1.4.0]: https://github.com/arisvia/cyrene-gateway/compare/v1.3.0...v1.4.0
[1.3.0]: https://github.com/arisvia/cyrene-gateway/compare/v1.2.4...v1.3.0
[1.2.4]: https://github.com/arisvia/cyrene-gateway/compare/v1.2.3...v1.2.4
[1.2.3]: https://github.com/arisvia/cyrene-gateway/compare/v1.2.2...v1.2.3
[1.2.2]: https://github.com/arisvia/cyrene-gateway/compare/v1.2.0...v1.2.2
[1.2.0]: https://github.com/arisvia/cyrene-gateway/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/arisvia/cyrene-gateway/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/arisvia/cyrene-gateway/releases/tag/v1.0.0
