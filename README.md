# golib

English | [简体中文](README_zh.md)

[![Go Reference](https://pkg.go.dev/badge/github.com/donkeywon/golib.svg)](https://pkg.go.dev/github.com/donkeywon/golib)
[![CI](https://github.com/donkeywon/golib/actions/workflows/ci.yml/badge.svg)](https://github.com/donkeywon/golib/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

A Go library for backend daemons and streaming I/O, centered on application bootstrapping, streaming pipelines, step workflows, and core runtime utilities.

- **Go requirement**: Go 1.27+

## Key Capabilities

- **Application Bootstrap & Supervision (`boot` + `daemon/*`)**: Unified YAML / CLI flags / environment variables / struct validation / `-h` & `-v` handling / OS signal watching, initializing daemons in registration order and shutting them down in reverse order with per-daemon timeouts.
- **Stateful vs. Stateless Layering (`boot` + `daemon/svcd` + `daemon/httpd`)**: Stateful infrastructure runs as `Daemon`s; stateless business logic runs as `Svc`s resolved on demand by `svcd`, keeping transport wiring (such as HTTP routes via `boot.OnCreated`) separate.
- **Streaming Pipelines (`pipeline` + `pipeline/workers`)**: Declarative `From().Stage().To().Run(ctx)` orchestration around a 1-method `Worker` interface, with layered wrappers (`BufRead`, `BufWrite`, `AsyncWrite`, `Tee`, `MultiWrite`) and opt-in hooks: `ZeroCopyWorker` (`os.Pipe`), `AbortDelayer` (grace period before force-aborting I/O on cancel), and `CloseWithError` (abort transactional writers on failure).
- **Workflows & Task Scheduling (`task` + `daemon/taskd`)**: Sequential step runner with LIFO `DeferSteps`, `ErrSkip`, and before/after hooks, paired with a `pond/v2` task daemon for ID-tracked concurrent execution and cancellation.
- **Stack Errors & Generic Registries (`errs` + `plugin` + `kvs`)**: Stack-trace errors with common-suffix frame folding and tree multi-error formatting; generic plugin registry with `CfgSetter[C]` fast path; concurrent generic maps.

## Core Concepts: Daemon vs. Svc

- **Daemon (Stateful)**: Implements `boot.Daemon` (`Run(ctx) error`, optional `Init(ctx) error`). Owns runtime state, background loops, connection pools, listeners, or resources requiring explicit shutdown (`httpd`, `dbp`, `raftd`, `taskd`, `metricsd`, `profd`). Supervised by `boot`.
- **Svc (Stateless)**: Implements `svcd.Svc` (`Init(ctx) error` only). Holds no background loop or independent resource lifecycle; encapsulates business logic using config, other `Svc`s, and stateful `Daemon`s. Resolved on demand by `svcd` and kept separate from transport layers.

## Quick Start

```bash
go get github.com/donkeywon/golib
```

Replace `yourapp` in the imports below with your own module path.

### 1. Bootstrapping, Service Dependencies & HTTP Wiring

Stateless services (`svc/user`, `svc/greeter`) register in their package `init()`; HTTP middleware and routes stay in `apiloader` and attach to `httpd` via `boot.OnCreated`. `boot` runs `Init` in registration order and stops daemons in reverse order (registering `httpd` last drains in-flight requests first):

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
	"yourapp/apiloader" // transitively imports svc/greeter -> svc/user to run init()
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

Config precedence: **CLI Flags / Env Vars > YAML File (`-c`) > Defaults**. Dots in namespaces become underscores in flags and env vars (e.g., `--httpd-addr` / `APP_HTTPD_ADDR`, `--demo_hello_greeter-prefix` / `APP_DEMO_HELLO_GREETER_PREFIX`):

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
<summary>Expand full example: svc/user/user.go, svc/greeter/greeter.go, apiloader/http.go</summary>

**`svc/user/user.go`** (stateless base service)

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

**`svc/greeter/greeter.go`** (depends on `user.Svc` and `metricsd`)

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

**`apiloader/http.go`** (HTTP middleware & route registration)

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

### 2. Streaming Pipeline Example

Pipe a file through `zstd -c` into a destination (such as `oss.MultiPartWriter`) via an async write queue. `WithAbortDelay` gives the subprocess a grace period on cancel; on failure or cancellation, `pipeline` skips flushing and calls `CloseWithError` on destinations that implement it:

```go
err := pipeline.New().
	From(srcReader, pipeline.BufRead(64<<10)).
	Stage(workers.NewCmd("zstd", "-c").WithAbortDelay(3 * time.Second)).
	To(dstWriter, pipeline.AsyncWrite(aio.BufSize(16<<20), aio.QueueSize(2))).
	Run(ctx)
```

## Package Overview

### Bootstrap & Daemons

| Package | What it does | When to use |
| :--- | :--- | :--- |
| `boot` | Loads YAML/flags/env config, validates structs, sets up logging, handles signals, and stops daemons in reverse order | Entry point for a daemon-based service process |
| `daemon/httpd` | `net/http` server daemon with custom `Router`, global middleware wrapping, and timed shutdown | Serving HTTP APIs or mounting `metricsd`/`profd` endpoints |
| `daemon/svcd` | `Namespace.Module.Name` service registry with on-demand dependency initialization and isolated registries | Organizing stateless business services with per-service config |
| `daemon/raftd` | HashiCorp Raft wrapper with BoltDB stores, file snapshots, batching/caching, membership APIs, and observers | Embedded consensus state machine or leader election |
| `daemon/dbp` | Manages named `database/sql` pools with startup readiness polling and Prometheus pool metrics | Services maintaining multiple SQL pools with health checks and pool visibility |
| `daemon/taskd` | `pond/v2`-backed task runner with async/sync submission, state queries, per-task cancel, and lifecycle hooks | Running and tracking long-lived background tasks by ID |
| `daemon/metricsd` | Per-instance `VictoriaMetrics/metrics` set and `/metrics` HTTP handler | Exporting Prometheus business, process, or FD metrics |
| `daemon/profd` | Exposes `pprof`, `fgprof`, `statsviz`, `prettytrace`, and `gops`, restricted to loopback by default | On-demand CPU, memory, goroutine, or contention profiling |

### Pipelines, Storage & I/O

| Package | What it does | When to use |
| :--- | :--- | :--- |
| `pipeline` | Multi-stage stream runner managing wrapper chains, `ZeroCopyWorker`, `AbortDelayer` delayed abort, and `CloseWithError` forced close | Chaining readers, commands/transforms, and writers without manual pipe lifecycle handling |
| `pipeline/workers` | Built-in `Cmd` (external command, bounded stderr capture, optional `AbortDelay`) and `Copy` (direct-copy aware) workers | Running CLI tools or copying streams inside a `pipeline` |
| `oss` | S3/OSS/OBS/Azure Blob/MinIO parallel `MultiPartWriter`, `AppendWriter`, and auto-signing `Reader` | Streaming to/from multiple cloud object stores without pulling vendor SDKs |
| `httpio` | `io.Reader`/`ReaderAt`/`WriterTo` over HTTP with Range resume, ETag checks, and retries | Downloading large files reliably or reading random ranges over HTTP |
| `aio` | Buffered `AsyncWriter` with buffer recycling, queue backpressure, and optional deadline flush | Decoupling writes from slow sinks or aggregating writes into fixed-size chunks |
| `tail` | Unix/Windows file `Reader` and refcounted fan-out `Watcher` (`fsnotify` + poll fallback) | Following log files that may be truncated, rotated, or deleted |
| `ratelimit` | Bidirectional `Fixed` and live-NIC-aware `Host` rate limiters | Throttling backup/sync traffic so it does not saturate host NIC bandwidth |

### Workflows, Errors & Core Packages

| Package | What it does | When to use |
| :--- | :--- | :--- |
| `task` / `task/step` | Sequential step runner with LIFO `DeferSteps`, `ErrSkip`, hooks, and `CmdStep` | Config-driven multi-step jobs that need rollback/cleanup steps |
| `errs` | Stack-trace errors with common-suffix frame folding, tree multi-error formatting, `PanicToErr`, and `LoadOnceError` | Keeping call stacks on errors without repeated stack dumps across `Wrap` layers |
| `plugin` | Generic plugin registry with direct `CfgSetter[C]` injection and reflection fallback | Instantiating typed components and config structs from string type keys |
| `kvs` | Generic concurrent `Map[K, V]` (`RWMutex` + snapshot `Range`) and `SyncMap[K, V]` | Type-safe concurrent maps without `sync.Map` assertions |
| `logs` | `zerolog` + `timberjack` rotating logger builder with `goid` hook and stack error marshaling | Configuring size/age-rotated compressed logs standalone or with `boot` |
| `buildinfo` | Populates version, VCS revision, commit time, and dirty flag from `debug.ReadBuildInfo()` | Printing build metadata on `-v` or startup logs |

### `util/*` Utilities

| Group | Packages | Purpose |
| :--- | :--- | :--- |
| **HTTP & Object Storage** | `util/httpc`, `util/httpu`, `util/ossutil` | Functional-option HTTP client; request/response helpers & `RecordResponseWriter`; multi-cloud OSS signing and `Head`/`List`/`Delete` |
| **OS, Process & Network** | `util/cmds`, `util/proc`, `util/eth`, `util/signals`, `util/paths` | `exec.Cmd` options (`GracefulStop`/`SetPgid`/`IsSignaled`); process-tree CPU/RSS/kill/wait; NIC speed lookup; cross-platform signals and path checks |
| **Serialization & Validation** | `util/jsons`, `util/yamls`, `util/v` | `go-json/v2` wrapper with string `time.Duration` codec; polymorphic `type`+`cfg` YAML unmarshaling via `plugin`; shared `validator/v10` instance |
| **I/O & Helpers** | `util/iou`, `util/conv`, `util/reflects`, `util` | `ReadFill` and ring-buffer `KeepLastWriter`; unsafe zero-copy `[]byte`/`string` conversion; nil/func-name reflection helpers; slice `Unique` |

## License

MIT — see [LICENSE](LICENSE).
