# golib

[English](README.md) | 简体中文

[![Go Reference](https://pkg.go.dev/badge/github.com/donkeywon/golib.svg)](https://pkg.go.dev/github.com/donkeywon/golib)
[![CI](https://github.com/donkeywon/golib/actions/workflows/ci.yml/badge.svg)](https://github.com/donkeywon/golib/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Go 后端服务与流式 I/O 基础库，围绕应用引导框架、流式管道、任务编排与常用基础件构建。

- **Go 版本要求**：Go 1.27+

## 核心功能

- **应用引导与守护监管（`boot` + `daemon/*`）**：统一处理 YAML / CLI Flags / 环境变量 / 结构体校验 / `-h` / `-v` / 信号监听，按注册顺序初始化 Daemon，并在退出时按逆序超时停机。
- **有状态与无状态分层（`boot` + `daemon/svcd` + `daemon/httpd`）**：用 `Daemon` 托管有状态基础设施，用 `svcd` 按需解析并初始化无状态 `Svc`，通过 `boot.OnCreated` 解耦业务与 HTTP 路由装配。
- **流式数据管道（`pipeline` + `pipeline/workers`）**：声明式 `From().Stage().To().Run(ctx)` 编排，`Worker` 仅需实现单方法；支持洋葱包装链（缓冲、异步写、`Tee`、`MultiWrite`）以及可选扩展接口 `ZeroCopyWorker`（`os.Pipe` 零拷贝）、`AbortDelayer`（取消后延迟强关宽限期）与 `CloseWithError`（失败时中止事务型写入）。
- **步骤式任务与任务池（`task` + `daemon/taskd`）**：支持 `DeferSteps` 逆序清理、`ErrSkip` 跳过与前后置 Hook 的顺序任务引擎，以及按 ID 管控并发任务的调度守护进程。
- **堆栈错误与泛型插件（`errs` + `plugin` + `kvs`）**：公共栈帧自动折叠的堆栈错误与多错误树形格式化；优先走 `CfgSetter[C]` 接口注入的泛型插件注册表；线程安全泛型 Map。

## 核心概念：Daemon 与 Svc

- **Daemon（有状态抽象）**：实现 `boot.Daemon`（`Run(ctx) error`，可选 `Init(ctx) error`）。持有运行时状态、常驻循环、连接池、监听端口或需要显式关闭的资源（如 `httpd`、`dbp`、`raftd`、`taskd`、`metricsd`、`profd`）。由 `boot` 统一启停。
- **Svc（无状态抽象）**：实现 `svcd.Svc`（仅 `Init(ctx) error`）。不持有常驻循环与独立资源生命周期，只封装业务逻辑，依赖配置、其他 `Svc` 和有状态 `Daemon`。由 `svcd` 按需解析依赖并初始化，不直接耦合传输层。

## 快速开始

```bash
go get github.com/donkeywon/golib
```

下面示例里的 `yourapp` 替换成你自己的模块路径。

### 1. 应用引导、服务依赖与 HTTP 装载

无状态服务（`svc/user`、`svc/greeter`）在各自包的 `init()` 中注册，HTTP 中间件与路由收口在 `apiloader` 中并通过 `boot.OnCreated` 挂载到 `httpd`。`boot` 按注册顺序执行 `Init`，退出时按逆序停机（`httpd` 放最后可先排空在途请求）：

**`cmd/demo/main.go`**

```go
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/daemon/httpd"
	"github.com/donkeywon/golib/daemon/metricsd"
	"github.com/donkeywon/golib/daemon/svcd"
	"yourapp/apiloader" // 间接导入 svc/greeter -> svc/user，触发各自 init() 注册
)

func main() {
	boot.Reg(metricsd.DaemonTypeMetricsd, metricsd.New, metricsd.NewCfg).
		Reg(svcd.DaemonTypeSvcd, svcd.New, svcd.NewCfg).
		Reg(httpd.DaemonTypeHTTPd, httpd.New, httpd.NewCfg)

	if err := boot.Boot(
		context.Background(),
		boot.EnvPrefix("APP"),
		boot.DaemonStopTimeout(15*time.Second),
		boot.OnCreated[httpd.HTTPd](httpd.DaemonTypeHTTPd, apiloader.LoadHTTP),
	); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
```

配置优先级：**CLI Flags / 环境变量 > YAML 文件（`-c`）> 默认值**。命名空间中的 `.` 在 Flag/Env 中转为 `_`（如 `--httpd-addr` / `APP_HTTPD_ADDR`、`--demo_hello_greeter-prefix` / `APP_DEMO_HELLO_GREETER_PREFIX`）：

```yaml
log:
  level: info
  filepath: stderr
httpd:
  addr: ":8080"
metricsd:
  httpEndpointPath: /metrics
demo:
  hello:
    greeter:
      prefix: "Hi"
```

<details>
<summary>展开完整示例：svc/user/user.go、svc/greeter/greeter.go、apiloader/http.go</summary>

**`svc/user/user.go`**（无状态基础服务）

```go
package user

import (
	"context"
	"strings"

	"github.com/donkeywon/golib/daemon/svcd"
)

const (
	NS     svcd.Namespace = "demo"
	Module svcd.Module    = "hello"
	Name   svcd.Name      = "user"
)

func init() {
	svcd.Reg[any](NS, Module, Name, func() svcd.Svc { return &Svc{} }, nil)
}

type Svc struct{}

func (s *Svc) Init(ctx context.Context) error { return nil }

func (s *Svc) DisplayName(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "Guest"
	}
	return "User#" + id
}
```

**`svc/greeter/greeter.go`**（依赖 `user.Svc` 和 `metricsd`）

```go
package greeter

import (
	"context"

	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/daemon/metricsd"
	"github.com/donkeywon/golib/daemon/svcd"
	"yourapp/svc/user"
)

const (
	NS     svcd.Namespace = "demo"
	Module svcd.Module    = "hello"
	Name   svcd.Name      = "greeter"
)

func init() {
	svcd.Reg(NS, Module, Name, func() svcd.Svc { return &Svc{} }, NewCfg)
}

type Cfg struct {
	Prefix string `yaml:"prefix" long:"prefix" env:"PREFIX" validate:"required"`
}

func NewCfg() Cfg {
	return Cfg{Prefix: "Hello"}
}

type Svc struct {
	cfg     Cfg
	user    *user.Svc
	metrics metricsd.Metricsd
}

func (s *Svc) SetCfg(cfg Cfg) { s.cfg = cfg }

func (s *Svc) Init(ctx context.Context) error {
	s.user = svcd.Get[*user.Svc](ctx, user.NS, user.Module, user.Name)
	s.metrics = boot.FromCtx(ctx).Get[metricsd.Metricsd](metricsd.DaemonTypeMetricsd)
	return nil
}

func (s *Svc) Greet(userID string) string {
	s.metrics.IncCounter("demo_greet_total")
	return s.cfg.Prefix + ", " + s.user.DisplayName(userID) + "!"
}
```

**`apiloader/http.go`**（独立装配 HTTP 中间件与路由）

```go
package apiloader

import (
	"context"
	"net/http"

	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/daemon/httpd"
	"github.com/donkeywon/golib/daemon/svcd"
	"github.com/donkeywon/golib/util/httpu"
	"github.com/rs/zerolog"
	"yourapp/svc/greeter"
)

func LoadHTTP(ctx context.Context, h httpd.HTTPd) {
	h.Use(httpMidCtx(ctx))

	h.HandleFunc("GET /ping", ping)
	h.HandleFunc("GET /api/greet/{id}", greet)
}

func httpMidCtx(bootCtx context.Context) func(http.Handler) http.Handler {
	booter := boot.FromCtx(bootCtx)
	l := zerolog.Ctx(bootCtx)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := boot.WithCtx(r.Context(), booter)
			ctx = l.WithContext(ctx)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func ping(w http.ResponseWriter, r *http.Request) {
	httpu.RespString(w, http.StatusOK, "pong")
}

func greet(w http.ResponseWriter, r *http.Request) {
	g := svcd.Get[*greeter.Svc](r.Context(), greeter.NS, greeter.Module, greeter.Name)
	httpu.RespString(w, http.StatusOK, g.Greet(r.PathValue("id")))
}
```

</details>

### 2. 流式管道示例

将文件送入 `zstd -c` 压缩并经异步缓冲写入目标（如 `oss.MultiPartWriter`）。`WithAbortDelay` 给子进程预留优雅退出宽限期；任一阶段失败或取消时，`pipeline` 跳过 `Flush` 并调用目标的 `CloseWithError` 中止写入：

```go
err := pipeline.New().
	From(srcReader, pipeline.BufRead(64<<10)).
	Stage(workers.NewCmd("zstd", "-c").WithAbortDelay(3 * time.Second)).
	To(dstWriter, pipeline.AsyncWrite(aio.BufSize(16<<20), aio.QueueSize(2))).
	Run(ctx)
```

## 包导航

### 应用引导与守护进程

| 包 | 做什么 | 什么时候用 |
| :--- | :--- | :--- |
| `boot` | 解析 YAML/Flags/Env、校验配置、初始化日志、监听信号并按逆序启停 Daemon | 作为服务进程入口，统一管理配置与多组件生命周期 |
| `daemon/httpd` | 封装 `net/http` Server，支持全局中间件包裹 `Router` 与超时关停 | 需要暴露 HTTP API 或挂接 `metricsd`/`profd` 端点 |
| `daemon/svcd` | 基于 `Namespace.Module.Name` 的服务注册表与按需依赖初始化容器 | 组织多个无状态业务模块并自动绑定各自配置 |
| `daemon/raftd` | 封装 HashiCorp Raft（BoltDB 存储、快照、批量提交、成员变更与事件回调） | 需要嵌入式强一致状态机或分布式选主 |
| `daemon/dbp` | 管理多个命名 `database/sql` 连接池，支持就绪轮询和 Prometheus 指标输出 | 服务需维护多个数据库连接池并监控连接状态 |
| `daemon/taskd` | 基于 `pond/v2` 的任务池，支持异步/同步提交、状态查询、单任务取消与 Hook | 需要按 ID 管控并发长耗时后台任务 |
| `daemon/metricsd` | 基于 `VictoriaMetrics/metrics` 的实例级指标集与 `/metrics` 端点 | 暴露 Prometheus 格式业务、进程或 FD 指标 |
| `daemon/profd` | 挂接 `pprof`/`fgprof`/`statsviz`/`prettytrace`/`gops`，默认仅限回环访问 | 线上排查 CPU、内存、goroutine 或锁竞争问题 |

### 流式管道、存储与 I/O

| 包 | 做什么 | 什么时候用 |
| :--- | :--- | :--- |
| `pipeline` | 多阶段流式编排，管理包装链、`ZeroCopyWorker`、`AbortDelayer` 延迟中止与 `CloseWithError` 强制关闭 | 串联读源、外部命令/转换步骤和写目标，避免手写管道与关闭竞态 |
| `pipeline/workers` | 内置 `Cmd`（外部命令 + stderr 截断收集 + 可选 `AbortDelay`）和 `Copy`（直通拷贝）Worker | 在 `pipeline` 中调用外部命令行工具或做流拷贝 |
| `oss` | S3/OSS/OBS/Azure Blob/MinIO 的并发分片写、追加写与自动签名读 | 不引入云厂商 SDK，直接流式读写多云对象存储 |
| `httpio` | 支持 `Read`/`ReadAt`/`WriteTo`、Range 断点续传、ETag 校验与重试的 HTTP 读取器 | 可靠拉取大文件或随机读取远端 HTTP 对象 |
| `aio` | 带缓冲池复用、队列背压与定时刷盘的异步 `AsyncWriter` | 将写入端与慢速下游 I/O 解耦，或按固定块大小聚合写入 |
| `tail` | Unix/Windows 文件跟踪 `Reader` 与引用计数扇出 `Watcher`（`fsnotify` + 轮询兜底） | 实时读取持续追加且可能被截断、轮转或删除的日志文件 |
| `ratelimit` | 固定速率（`Fixed`）与按网卡实时流量动态调整（`Host`）的双向限速器 | 限制备份/同步任务带宽，防止打满宿主机网卡 |

### 任务流、错误与基础包

| 包 | 做什么 | 什么时候用 |
| :--- | :--- | :--- |
| `task` / `task/step` | 顺序步骤引擎，支持 `DeferSteps` 逆序清理、`ErrSkip`、Hook 与 `CmdStep` | 定义可配置的多步运维/部署流程并保证失败回滚 |
| `errs` | 带堆栈与公共栈帧去重的错误库，含树形多错误格式化、`PanicToErr`、`LoadOnceError` | 需要保留错误调用栈且不希望多层 `Wrap` 打印重复堆栈 |
| `plugin` | 泛型插件注册表，优先走 `CfgSetter[C]` 接口注入配置 | 按字符串类型名动态创建组件实例和对应配置结构体 |
| `kvs` | 泛型线程安全 `Map[K, V]`（`RWMutex` + 快照遍历）与 `SyncMap[K, V]` | 需要类型安全的并发 Map，省去 `sync.Map` 的类型断言 |
| `logs` | 基于 `zerolog` + `timberjack` 的轮转日志构建器，附加 `goid` 与错误堆栈序列化 | 配合 `boot` 或独立创建按大小/天数切分并压缩的日志器 |
| `buildinfo` | 启动时从 `debug.ReadBuildInfo()` 填充版本、Commit Hash、提交时间与 Dirty 标记 | 输出构建信息（`-v` 或启动日志） |

### `util/*` 工具包

| 分类 | 包含包 | 用途 |
| :--- | :--- | :--- |
| **HTTP 与对象存储** | `util/httpc`、`util/httpu`、`util/ossutil` | 函数式 Option HTTP 客户端；HTTP 响应/请求编解码与 `RecordResponseWriter`；多云对象存储签名及 `Head`/`List`/`Delete` |
| **系统、进程与网络** | `util/cmds`、`util/proc`、`util/eth`、`util/signals`、`util/paths` | `exec.Cmd` 配置项（`GracefulStop`/`SetPgid`/`IsSignaled`）；进程树 CPU/RSS/强杀/退出等待；获取网卡速率；跨平台信号与路径存在性检查 |
| **序列化与校验** | `util/jsons`、`util/yamls`、`util/v` | `go-json/v2` 封装（支持 `time.Duration` 字符串编解码）；基于 `plugin` 的多态 YAML 反序列化；全局 `validator/v10` 实例 |
| **I/O 与基础辅助** | `util/iou`、`util/conv`、`util/reflects`、`util` | `ReadFill` 与环形缓冲 `KeepLastWriter`；`unsafe` 零拷贝 `[]byte`/`string` 转换；反射判空/取函数名；切片去重 `Unique` |

## 许可证

MIT，见 [LICENSE](LICENSE)。
