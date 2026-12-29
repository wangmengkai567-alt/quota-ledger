# Tally

Tally 是单实例、单项目的 OpenAI Chat Completions 兼容网关。它在调用上游前原子冻结 token 预算，按可信的逐笔用量结算；缺少用量时保留待对账记录，支持超时保守扣减和迟到证据调差。数据库是唯一的余额来源，网关不保存提示词或回答原文。

## 从干净环境启动

前提：Docker Engine 与 Docker Compose v2。运行 Python 示例另需 Python 3.10+。

```bash
cp .env.example .env             # Windows PowerShell: Copy-Item .env.example .env
docker compose up --detach --build
docker compose ps
curl http://127.0.0.1:8080/healthz
```

Compose 启动 PostgreSQL 17、可控模拟上游和网关。默认业务端口为 `8080`，独立管理端口为 `8081`，模拟上游管理端口为 `18081`，均只绑定 `127.0.0.1`；PostgreSQL 不暴露到宿主机。数据保存在命名卷 `postgres-data` 中。

默认令牌只用于本机体验。部署到共享环境前，必须在 `.env` 中更换 `TALLY_API_KEY`、`TALLY_MAINTENANCE_TOKEN`、`TALLY_METRICS_TOKEN` 和 `POSTGRES_PASSWORD`。`.env` 已被 Git 忽略，不要提交真实凭证。

停止服务但保留账本：

```bash
docker compose down
```

仅在确定要永久删除本项目本地账本时使用 `docker compose down --volumes`。

## 调用示例

安装 Python SDK 并运行流式示例：

```bash
python -m pip install openai
python examples/client.py
```

示例显式设置 `max_retries=0`，为逻辑调用生成 UUID `Idempotency-Key`，读取 `X-Request-Id`，再查询账本。同一次提交需要重提时必须复用原键；网关不保存历史回答，不能重放响应。

也可以直接调用：

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer local" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: 5f0a49ed-164f-4a76-a2ed-3a7f7b6855f2" \
  -d '{"model":"mock-qwen","messages":[{"role":"user","content":"你好"}],"stream":false,"max_completion_tokens":64}'
```

业务凭证可调用模型并查询 `GET /api/ledger/{request_id}`。重复请求返回 `409` 和 `ledger_url`，同键不同内容返回 `422`，余额不足返回 `402`。修正余额不足后可复用原键。

### 接入真实服务商

在 `.env` 中配置需要的凭证，然后重新创建网关：

```dotenv
DASHSCOPE_API_KEY=replace-with-bailian-key
WHU_MAAS_API_KEY=replace-with-whu-key
```

```bash
docker compose up --detach --force-recreate gateway
```

百炼模型名为 `qwen3.8-flash`，武大模型名为 `deepseek-flash`。未配置凭证的模型返回 `503`，不会退回模拟上游。真实调用与模拟调用必须分别记录；当前默认估算余量仍需按实现方案的小样本流程校准。

## 端口与权限

| 地址 | 凭证 | 用途 |
|---|---|---|
| `POST :8080/v1/chat/completions` | 业务 Bearer 令牌 | 发起非流式或流式调用 |
| `GET :8080/api/ledger/{request_id}` | 业务 Bearer 令牌 | 查询本项目请求账本 |
| `POST :8081/api/ledger/{request_id}/reconcile` | 维护者 Bearer 令牌 | 导入已核实的逐笔服务商证据 |
| `GET :8081/metrics` | 监控 Bearer 令牌 | 读取余额、账务状态及耗时指标 |
| `GET :8081/`（含 `/console/api/`） | 本机回环浏览器会话；API 兼容维护者 Bearer | Web 管理控制台页面与数据接口 |
| `GET :8080/healthz` | 无 | 本机健康检查 |

## Web 管理控制台

网关镜像内嵌了零外部依赖的单页管理界面，随网关启动，无需额外前端构建或 CDN 访问：

```bash
docker compose up --detach --build
# 浏览器打开管理端口（仅绑定 127.0.0.1）
# http://127.0.0.1:8081/
```

直接打开上述地址即可使用，**没有登录页，也不需要复制维护者令牌**。受信任的回环导航会自动获得 24 小时有效的 `HttpOnly; SameSite=Strict` 会话 Cookie；Cookie 经签名并绑定 Host，网关重启后自动更新。维护者令牌只用于独立管理接口和脚本调用 `/console/api/`，不会发送给浏览器或写入 Web Storage。控制台包含四个模块：

- **总览看板**：预算恒等式（可用 + 冻结 + 净扣 = 预算 + 欠额）、冻结/净扣/欠额卡片、配额占用条、六种账务状态分布（点击跳转筛选）、预占/结算/行锁平均耗时、最近请求与最新 `quota_ledger` 流水，支持自动刷新。
- **请求账本**：按账务状态、模型、客户端结果及 Request ID / 幂等键分页检索；抽屉详情展示预占拆解对比实耗、关键截止时间、完整账务流水时间线及读取时刻配额快照。
- **对账中心**：列出 `UNCERTAIN`（待对账）与 `CONSERVATIVE_SETTLED`（保守扣减）队列及截止时间，自动带入尝试上下文，支持表单与 JSON 两种证据模式导入，直观展示退差/补差/重复证据结果。
- **调试台**：直接向 `/v1/chat/completions` 发起真实非流式或 SSE 流式调用（经管理端代理并服务端注入业务令牌），支持自定义幂等键、`enable_thinking`、`include_usage`、主动「断开连接」模拟客户端断连，以及实时追踪账本从预占冻结到结算/待对账的流转。遇到待对账可一键跳转对账中心完成闭环验证。

安全约束：静态页面与脚本不含任何凭证；`/console/api/` 校验有效浏览器会话或维护者 Bearer 令牌，并带 CSP 等安全响应头。会话请求同时检查回环 Host、Origin 与 Fetch Metadata，拒绝跨站请求和 DNS rebinding；非回环 Host 不会自动获得会话。该机制面向本机单用户控制台，不是远程多用户身份系统，共享或公网部署应在 TLS 反向代理上完成身份认证，不应直接暴露管理端口。模型列表不返回上游 API Key。网关仍坚持**不保存提示词或回答原文**，调试台对话内容只存在于当前浏览器标签页内存中；账本列表与详情也只展示元数据、token 用量与流水事件。管理端口同时承载 SSE 调试，因此与业务端口一致使用逐次写入期限而非全局 `WriteTimeout`（对账/查询接口仍有独立超时与请求体上限保护）。

`/metrics` 导出预算、冻结、净扣、可用额、欠额，以及预占、结算和项目行锁等待的累计秒数与次数。耗时差值除以次数差值可得到区间均值。

网关使用 PostgreSQL 会话锁保证单实例运行。**不要用 Compose 或多副本编排同时扩展多个网关实例。** 重启时不会根据数据库状态补发上游请求。

## P4 模拟验收

验收脚本只使用 Python 标准库。以下命令使用独立 Compose 项目 `tally-p4`、独立端口 `18080`–`18082` 和独立数据卷，不读取或删除默认项目的账本：

```bash
python examples/acceptance.py --scenario all --output bin/p4-acceptance.json
```

它覆盖：

- 100 路并发抢 10,000 token：10 笔准入、90 笔拒绝、上游仅收到 10 次；
- 思考阶段断流、待对账和模拟逐笔审计导入；
- `RESERVED`、`IN_FLIGHT`、已结算三条崩溃恢复路径及重复重启；
- 400 token 保守扣减、168 token 迟到证据退差 232、重复证据和到期竞争；
- 同键并发、余额不足后原键复用，以及结算提交前阻止最终用量和 `[DONE]` 提前发送。

可单独运行 `--scenario concurrency|disconnect|recovery|late-evidence|idempotency|blocked-trailer`。默认结束后清理独立项目；调试时加 `--keep` 保留最后一个场景。

崩溃场景用数据库状态夹具表示预占后、取得发送权后和已提交结算三个故障点，再向网关发送 `SIGKILL`；它不会为了构造故障而补发模型请求。

### 真实断流的两步验收

真实百炼或武大验收不能使用模拟证据替代。先在隔离项目中发起断流并保留现场：

```bash
python examples/acceptance.py --scenario disconnect --model qwen3.8-flash --keep
```

脚本在收到思考分片后断开，输出原 `request_id`，并在用量仍未知时以失败状态停止，等待真实审计记录。按该请求的尝试 ID、服务商、账户范围和上游请求 ID 核实审计 JSON，保存为 `evidence.json`，然后导入原现场，不会再次调用模型：

```bash
python examples/acceptance.py --scenario disconnect --model qwen3.8-flash \
  --request-id 原请求ID --evidence evidence.json
```

武大使用 `--model deepseek-flash`。缺少逐笔证据时，真实用量必须保持为空，不得用账户汇总差值入账。

## 同机性能对照

先启动一套干净默认环境，再运行：

```bash
docker compose up --detach --build
python examples/benchmark.py --requests 200 --warmup 20 --concurrency 20 \
  --chunk-delay-ms 20 --output bin/p4-benchmark.json
```

脚本在相同机器、相同模拟上游和分片节奏下，分别测量直连与经网关转发。报告样本量、并发、失败率、吞吐、首正文及端到端延迟的均值和 P50/P95/P99，并计算预占、结算和项目行锁等待均值。取消后的资源回收单独测量，不计入吞吐样本。

这些数字只代表可控模拟上游，不能写成真实模型吞吐。本机验收数据见 `docs/P4验收报告.md`。

## 开发检查

```bash
go fmt ./...
go test ./...
go vet ./...
go build ./cmd/gateway ./cmd/mockupstream
docker compose config --quiet
```

`go test ./...` 默认运行单元测试；未设置数据库地址时会跳过 PostgreSQL 集成测试。可用隔离数据库运行完整回归：

```bash
docker run --rm --detach --name tally-test-postgres \
  -e POSTGRES_USER=tally -e POSTGRES_PASSWORD=test -e POSTGRES_DB=tally \
  -p 127.0.0.1:55432:5432 postgres:17-alpine
until docker exec tally-test-postgres pg_isready -U tally -d tally >/dev/null 2>&1; do sleep 1; done
export TALLY_TEST_DATABASE_URL='postgres://tally:test@127.0.0.1:55432/tally?sslmode=disable'
go test -race ./...
docker stop tally-test-postgres
```

集成测试覆盖并发预占、幂等竞争、事务回滚、据实结算、启动恢复、正负及零调差、证据与保守结算竞争、实例锁失效、异常 SSE 末尾帧、客户端断连分类，以及上游 4xx/3xx 与拨号失败释放冻结（`RELEASED`）、流 ID 去重与冲突检测。`ledger`、`proxy` 与 `console` 包的集成测试分别使用默认测试库、自动创建的 `tally_proxy_test` 库和自动创建的 `tally_console_test` 库，避免并行包争抢同一实例咨询锁；测试账号需具备 `CREATE DATABASE` 权限。CI 使用 PostgreSQL 17 强制执行这些测试、竞态检测、格式检查、静态检查和构建；六个端到端场景仍由上述验收脚本复现。
