# AGENTS.md

Forgejo webhook 驱动的 Renovate 调度器:接收 webhook、按仓库合并事件、在 Docker 或子进程里跑
Renovate,并把运行记录写进 SQLite。README 是面向用户的功能与配置说明,这里只写改代码需要知道的。

## 目录

- `internal/app` — 全部应用逻辑,单包:
  - `app.go` 启动装配;`config.go` 环境变量;
  - `webhook.go` 签名校验、去重、`decideTrigger` 触发策略;
  - `queue.go` + `scheduler.go` 队列表与 dispatcher;
  - `runner.go` `Executor`,把一次运行落库;
  - `store.go` ent/SQLite 读写;`ui.go` 页面与 API;`oauth.go` 登录;
  - `forgejo.go` 唯一的 Forgejo REST 客户端。
- `internal/runner` — `Runner` 接口与 `RunRequest`/`RunResult`;`docker/`、`system/` 是后端实现。
- `internal/ent` — ent 生成代码,不要手改;schema 在 `internal/ent/schema`。
- `internal/app/web` — 服务端渲染的模板与静态资源,没有前端构建步骤。

## 命令

```sh
go build ./...
go vet ./...
go test -race ./...
golangci-lint run
```

改了 `internal/ent/schema` 之后必须重新生成,否则编译不过:

```sh
go run entgo.io/ent/cmd/ent generate ./internal/ent/schema
```

## 约定

- **时间列**直接用 `field.Time`,Go 侧就是 `time.Time`,不要自定义 GoType 或用
  `field.Int64` 存时间。SQLite DSN 由 `forceSQLiteTimeParams` 强制
  `_time_format=sqlite&_timezone=UTC&_texttotime=1`:时间以 UTC 文本存储和比较,读回为
  `time.Time`;不要绕过这个 DSN 直接打开数据库。
- **日志**统一用 `rs/zerolog` 的包级 `logger`(见 `internal/app/log.go`),不要用标准库 `log`。
- **调度只有一个入口**:任何运行来源(webhook、手动、enable、启动扫描、周期扫描)都调用
  `Scheduler.Enqueue` → `Store.ScheduleRun`,由它 upsert `queue` 表的唯一一行。不要绕过它
  直接创建 queue 行或直接调用 executor。
- **运行后的副作用**(重试、状态上报等)放在 `scheduler.execute`,不要塞进
  `internal/runner` 的后端;后端只负责执行 Renovate 和写日志。
- **Runner 接口**定义在 `internal/runner`,新后端放到自己的子包,并在 `NewRunner` 里选择;
  需要一次性准备工作的实现 `runner.Preparer`。
- **Forgejo 调用**一律走 `ForgejoClient`(`internal/app/forgejo.go`)的 `forgejoRequest` /
  `checkResponse`,不要另建 HTTP client 或自己解析错误体。OAuth token 只用于管理 webhook,
  Renovate 永远用 `RENOVATE_TOKEN`。
- 触发策略只改 `decideTrigger`,并同步更新 README 的 Trigger rules 表格。

## 测试

- 测试与代码同包(`package app`),用 `OpenStore(ctx, t.TempDir())` 起真实 SQLite,不 mock store。
- 涉及调度/队列的行为改动用 `scheduler_test.go`、`queue_test.go` 覆盖。

## 注意

- `queue` 表变更会影响跨重启的 pending 语义和首页 `/api/status` 的 queued/running 展示。
- 不要随手升级 `go.mod` 依赖或改锁文件;`tools.go` 里的 ent 生成器是刻意 pin 住的。
