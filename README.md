![Cyrene Gateway](docs/assets/banner.jpg)

# Cyrene Gateway

自托管的 **LLM API 网关**：将 OpenAI、Anthropic、Gemini、GitHub Copilot、Qoder 等多家提供商统一收敛到 OpenAI / Anthropic 兼容协议，内置连接池、故障回退、配额冷却、用量统计与管理面板。

单二进制、零外部依赖（内嵌 SQLite），Go 1.27 + Solid.js 实现。

## 核心特性

- **统一协议网关**：兼容 OpenAI（`/v1/chat/completions`、`/v1/responses`、`/v1/embeddings`、`/v1/images/generations`、`/v1/audio/*`、`/v1/models`）及 Anthropic（`/v1/messages`）。
- **多提供商与认证**：支持主流 LLM 与媒体/搜索服务（ElevenLabs、Stability AI、Tavily、Exa）；兼容 API Key、OAuth（PKCE/设备码/Token 导入）与 Cookie 认证。
- **智能调度与容灾**：多模型 Combo（Fallback / Round-Robin / Sticky）、会话级账号亲和（保活上游 KV 缓存）、指数退避冷却（2s～5m）与思考推理参数自适应转译。
- **安全与监控**：拨号期 SSRF 防护（`SafeHTTPClient`）与代理池、DNS 重绑定与分级 CORS 校验、Argon2id 密码与登录限速、逐请求 Token/成本记账、Loopguard 死循环拦截与 SSE 实时看板。

## 快速开始

```bash
# 1. 构建前端面板（产物嵌入二进制）
cd webui && npm ci && npm run build && cd ..

# 2. 构建并运行网关
go build -o cyrene-gateway ./cmd/gateway
./cyrene-gateway
```

默认面板 `http://127.0.0.1:20128`，OpenAI 端点 `/v1/chat/completions`，健康检查 `GET /api/health`，数据目录 `~/.cyrene-gateway/`。

## 配置项

| 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `-host` | `CYRENE_HOST` | `0.0.0.0` | 监听地址 |
| `-port` | `CYRENE_PORT` | `20128` | 监听端口 |
| `-data-dir` | `CYRENE_DATA_DIR` | `~/.cyrene-gateway` | 数据目录（SQLite 与密钥） |
| `-secret` | `CYRENE_SECRET` | 空 | HMAC 主密钥（空则首启生成并落盘） |
| `-admin-password` | `CYRENE_ADMIN_PASSWORD` | 空 | 初始管理密码覆盖（空则首启自动生成） |
| `-dashboard` | `CYRENE_DASHBOARD` | 空 | 本地面板目录（前端调试用） |
| `-panel-url` | `CYRENE_PANEL_URL` | 空 | 面板更新包 URL |
| `-allow-private-networks` | `CYRENE_ALLOW_PRIVATE_NETWORKS` | `false` | 允许出站访问私网（仅本地测试） |
| `-v`, `-version` | - | `false` | 打印版本并退出 |
| `-h`, `-help` | - | `false` | 显示帮助信息 |

## 开发

```bash
go vet ./... && go test -race ./...
cd webui && npm ci && npm run typecheck && npm test && npm run build
```

详见 [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) 与 [CHANGELOG.md](CHANGELOG.md)。

## License

[MIT](LICENSE) © 2026 arisvia
