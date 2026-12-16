package boot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ── 测试替身 ────────────────────────────────────────────────────────────────

var errBoom = errors.New("boom")

type fakeLoggerCreator struct{ err error }

func (f *fakeLoggerCreator) Create() (zerolog.Logger, error) {
	if f.err != nil {
		return zerolog.Nop(), f.err
	}
	return zerolog.Nop(), nil
}

// valueLoggerCreator 值类型, 覆盖 cloneLoggerCreator 的 ToPointerIfNot 分支
type valueLoggerCreator struct{}

func (valueLoggerCreator) Create() (zerolog.Logger, error) { return zerolog.Nop(), nil }

// sliceLoggerCreator 指针指向非 struct, 覆盖 cloneLoggerCreator 的非 struct 分支
type sliceLoggerCreator []int

func (s *sliceLoggerCreator) Create() (zerolog.Logger, error) { return zerolog.Nop(), nil }

type testDaemonCfg struct {
	Name string `yaml:"name" json:"name" validate:"required"`
	Num  int    `yaml:"num"  json:"num"`
}

type testDaemon struct {
	cfg      testDaemonCfg
	initFn   func(context.Context) error
	runFn    func(context.Context) error
	created  func()
	initSeen bool
}

func (d *testDaemon) SetCfg(cfg testDaemonCfg) { d.cfg = cfg }

func (d *testDaemon) Init(ctx context.Context) error {
	d.initSeen = true
	if d.initFn != nil {
		return d.initFn(ctx)
	}
	return nil
}

func (d *testDaemon) Run(ctx context.Context) error {
	if d.created != nil {
		d.created()
	}
	if d.runFn != nil {
		return d.runFn(ctx)
	}
	<-ctx.Done()
	return nil
}

// plainDaemon 没有 Init, 覆盖 initDaemons 的非 initializer 分支
type plainDaemon struct {
	runFn func(context.Context) error
}

func (d *plainDaemon) Run(ctx context.Context) error {
	if d.runFn != nil {
		return d.runFn(ctx)
	}
	<-ctx.Done()
	return nil
}

// blockUntilDone 是 daemon Run 的常见形态: 等 ctx 结束
func blockUntilDone(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func nopLoggerOpt() Option {
	return WithLoggerCreator("log", &fakeLoggerCreator{})
}

func writeCfgFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cfg.yaml")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

// withArgs 替换 os.Args, 避免 go test 的参数被 flag parser 解析后 os.Exit
func withArgs(t *testing.T, args ...string) {
	t.Helper()
	old := os.Args
	os.Args = args
	t.Cleanup(func() { os.Args = old })
}

// ── Booter 构造 / 注册 ──────────────────────────────────────────────────────

func TestNewAndDefault(t *testing.T) {
	b := New()
	require.NotNil(t, b)
	assert.NotNil(t, b.pluginRegistry)
	assert.NotNil(t, b.additionalCfgMap)
	assert.Empty(t, b.daemonTypes)
}

func TestReg(t *testing.T) {
	creator := func() Daemon { return &testDaemon{} }

	tests := []struct {
		name      string
		prepare   func(b *Booter)
		reg       func(b *Booter)
		wantPanic bool
		wantTypes []DaemonType
	}{
		{
			name:      "empty type panics",
			reg:       func(b *Booter) { b.Reg[testDaemonCfg]("", creator, nil) },
			wantPanic: true,
		},
		{
			name:      "conflict with additional cfg panics",
			prepare:   func(b *Booter) { b.RegCfg("dup", &testDaemonCfg{}) },
			reg:       func(b *Booter) { b.Reg[testDaemonCfg]("dup", creator, nil) },
			wantPanic: true,
		},
		{
			name: "appends in order",
			reg: func(b *Booter) {
				b.Reg[testDaemonCfg]("d1", creator, nil)
				b.Reg[testDaemonCfg]("d2", creator, nil)
			},
			wantTypes: []DaemonType{"d1", "d2"},
		},
		{
			name: "duplicate keeps single entry",
			reg: func(b *Booter) {
				b.Reg[testDaemonCfg]("d1", creator, nil)
				b.Reg[testDaemonCfg]("d1", creator, nil)
			},
			wantTypes: []DaemonType{"d1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			if tc.prepare != nil {
				tc.prepare(b)
			}

			if tc.wantPanic {
				assert.Panics(t, func() { tc.reg(b) })
				return
			}
			tc.reg(b)
			assert.Equal(t, tc.wantTypes, b.daemonTypes)
		})
	}
}

func TestRegCfg(t *testing.T) {
	var nilCfg *testDaemonCfg

	tests := []struct {
		name      string
		prepare   func(b *Booter)
		reg       func(b *Booter)
		wantPanic bool
		wantKeys  []string
	}{
		{
			name:     "normal",
			reg:      func(b *Booter) { b.RegCfg("c1", &testDaemonCfg{}) },
			wantKeys: []string{"c1"},
		},
		{
			name: "re-register keeps single key",
			reg: func(b *Booter) {
				b.RegCfg("c1", &testDaemonCfg{})
				b.RegCfg("c1", &testDaemonCfg{Num: 2})
			},
			wantKeys: []string{"c1"},
		},
		{
			name:      "conflict with daemon panics",
			prepare:   func(b *Booter) { b.Reg[testDaemonCfg]("c1", func() Daemon { return &testDaemon{} }, nil) },
			reg:       func(b *Booter) { b.RegCfg("c1", &testDaemonCfg{}) },
			wantPanic: true,
		},
		{
			name:      "nil cfg panics",
			reg:       func(b *Booter) { b.RegCfg("c1", nilCfg) },
			wantPanic: true,
		},
		{
			name:      "empty name panics",
			reg:       func(b *Booter) { b.RegCfg("", &testDaemonCfg{}) },
			wantPanic: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			if tc.prepare != nil {
				tc.prepare(b)
			}
			if tc.wantPanic {
				assert.Panics(t, func() { tc.reg(b) })
				return
			}
			tc.reg(b)
			assert.Equal(t, tc.wantKeys, b.additionalCfgKeys)
		})
	}
}

// providerDaemon 以 daemon 身份提供额外配置, 覆盖 collectAdditionalCfgs 的 provider 分支
type providerDaemon struct {
	plainDaemon
	cfgs []AdditionalCfg
}

func (d *providerDaemon) AdditionalCfgs() []AdditionalCfg { return d.cfgs }

func TestCollectAdditionalCfgs(t *testing.T) {
	tests := []struct {
		name      string
		prepare   func(b *Booter)
		create    bool
		wantPanic bool
		wantNames []string
	}{
		{
			name:   "empty",
			create: true,
		},
		{
			name:      "keys only keeps order",
			prepare:   func(b *Booter) { b.RegCfg("c1", &testDaemonCfg{}); b.RegCfg("c2", &testDaemonCfg{}) },
			create:    true,
			wantNames: []string{"c1", "c2"},
		},
		{
			name: "daemon provider cfgs append after keys",
			prepare: func(b *Booter) {
				b.RegCfg("c1", &testDaemonCfg{})
				b.Reg[any]("d1", func() Daemon {
					return &providerDaemon{cfgs: []AdditionalCfg{
						NewAdditionalCfg("p1", &testDaemonCfg{}),
						NewAdditionalCfg("p2", &testDaemonCfg{}),
					}}
				}, nil)
			},
			create:    true,
			wantNames: []string{"c1", "p1", "p2"},
		},
		{
			name: "daemon without provider is skipped",
			prepare: func(b *Booter) {
				b.Reg[any]("d1", func() Daemon { return &plainDaemon{} }, nil)
			},
			create: true,
		},
		{
			// 前置条件: 必须先 createDaemons, 否则 daemon 提供的 cfg 会被静默跳过
			name: "daemons not created skips provider cfg",
			prepare: func(b *Booter) {
				b.Reg[any]("d1", func() Daemon {
					return &providerDaemon{cfgs: []AdditionalCfg{NewAdditionalCfg("p1", &testDaemonCfg{})}}
				}, nil)
			},
		},
		{
			name: "invalid cfg panics",
			prepare: func(b *Booter) {
				b.Reg[any]("d1", func() Daemon { return &providerDaemon{cfgs: []AdditionalCfg{{}}} }, nil)
			},
			create:    true,
			wantPanic: true,
		},
		{
			name: "daemon conflict panics",
			prepare: func(b *Booter) {
				b.Reg[any]("d1", func() Daemon {
					return &providerDaemon{cfgs: []AdditionalCfg{NewAdditionalCfg("d1", &testDaemonCfg{})}}
				}, nil)
			},
			create:    true,
			wantPanic: true,
		},
		{
			name: "duplicate with registered cfg panics",
			prepare: func(b *Booter) {
				b.RegCfg("c1", &testDaemonCfg{})
				b.Reg[any]("d1", func() Daemon {
					return &providerDaemon{cfgs: []AdditionalCfg{NewAdditionalCfg("c1", &testDaemonCfg{})}}
				}, nil)
			},
			create:    true,
			wantPanic: true,
		},
		{
			name: "duplicate between daemons panics",
			prepare: func(b *Booter) {
				b.Reg[any]("d1", func() Daemon {
					return &providerDaemon{cfgs: []AdditionalCfg{NewAdditionalCfg("c1", &testDaemonCfg{})}}
				}, nil)
				b.Reg[any]("d2", func() Daemon {
					return &providerDaemon{cfgs: []AdditionalCfg{NewAdditionalCfg("c1", &testDaemonCfg{})}}
				}, nil)
			},
			create:    true,
			wantPanic: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			if tc.prepare != nil {
				tc.prepare(b)
			}
			if tc.create {
				require.NoError(t, b.createDaemons())
			}

			if tc.wantPanic {
				assert.Panics(t, func() { b.collectAdditionalCfgs() })
				return
			}

			got := b.collectAdditionalCfgs()
			var names []string
			for _, ac := range got {
				names = append(names, ac.name)
			}
			assert.Equal(t, tc.wantNames, names)
		})
	}
}

// ── Get ─────────────────────────────────────────────────────────────────────

func TestGet(t *testing.T) {
	tests := []struct {
		name      string
		daemons   map[DaemonType]*daemonInfo
		get       func(b *Booter)
		wantPanic bool
		want      Daemon
	}{
		{
			name:      "not exists panics",
			get:       func(b *Booter) { b.Get[*testDaemon]("nope") },
			wantPanic: true,
		},
		{
			name:      "wrong type panics",
			daemons:   map[DaemonType]*daemonInfo{"d1": {d: &plainDaemon{}}},
			get:       func(b *Booter) { b.Get[*testDaemon]("d1") },
			wantPanic: true,
		},
		{
			name:    "ok",
			daemons: map[DaemonType]*daemonInfo{"d1": {d: &testDaemon{}}},
			get: func(b *Booter) {
				require.IsType(t, &testDaemon{}, b.Get[*testDaemon]("d1"))
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			b.daemonsMap = tc.daemons

			if tc.wantPanic {
				assert.Panics(t, func() { tc.get(b) })
				return
			}
			tc.get(b)
		})
	}
}

// ── cfgMap / flag parser ────────────────────────────────────────────────────

func TestBuildCfgMap(t *testing.T) {
	tests := []struct {
		name      string
		prepare   func(b *Booter)
		clone     bool
		wantPanic bool
		wantKeys  []string
		wantClone bool
	}{
		{
			name:     "logger only",
			wantKeys: []string{"log"},
		},
		{
			name: "daemon cfg and additional cfg",
			prepare: func(b *Booter) {
				b.Reg[testDaemonCfg]("d1", func() Daemon { return &testDaemon{} }, func() testDaemonCfg { return testDaemonCfg{} })
				b.RegCfg("c1", &testDaemonCfg{})
			},
			wantKeys: []string{"log", "d1", "c1"},
		},
		{
			name: "daemon without cfg creator skipped",
			prepare: func(b *Booter) {
				b.Reg[any]("d1", func() Daemon { return &plainDaemon{} }, nil)
			},
			wantKeys: []string{"log"},
		},
		{
			name: "clone returns copies",
			prepare: func(b *Booter) {
				b.RegCfg("c1", &testDaemonCfg{Num: 7})
			},
			clone:     true,
			wantKeys:  []string{"log", "c1"},
			wantClone: true,
		},
		{
			name: "daemon type equals logger cfg key panics",
			prepare: func(b *Booter) {
				b.Reg[any]("log", func() Daemon { return &plainDaemon{} }, nil)
			},
			wantPanic: true,
		},
		{
			name:      "additional cfg equals logger cfg key panics",
			prepare:   func(b *Booter) { b.RegCfg("log", &testDaemonCfg{}) },
			wantPanic: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			if tc.prepare != nil {
				tc.prepare(b)
			}
			opts := createOptions(nopLoggerOpt())

			if tc.wantPanic {
				assert.Panics(t, func() { b.buildCfgMap(&opts, b.collectAdditionalCfgs(), tc.clone) })
				return
			}

			cfgMap, cfgKeys := b.buildCfgMap(&opts, b.collectAdditionalCfgs(), tc.clone)
			assert.Equal(t, tc.wantKeys, cfgKeys)
			assert.Len(t, cfgMap, len(tc.wantKeys))

			if tc.wantClone {
				orig := b.additionalCfgMap["c1"].ptr
				assert.NotSame(t, orig, cfgMap["c1"], "clone=true 必须返回副本")
				assert.Equal(t, orig, cfgMap["c1"])
			}
		})
	}
}

type dupTagCfg struct {
	A string `long:"dup"`
	B string `long:"dup"`
}

func TestMustBuildFlagParser(t *testing.T) {
	opts := createOptions(nopLoggerOpt())

	assert.Panics(t, func() {
		mustBuildFlagParser(&opts, map[string]any{"bad": &dupTagCfg{}}, []string{"bad"})
	})
}

func TestBuildFlagParser(t *testing.T) {
	tests := []struct {
		name      string
		prepare   func(b *Booter)
		envPrefix string
		cfgMap    map[string]any
		cfgKeys   []string
		wantErr   bool
	}{
		{
			name:    "no cfg groups",
			cfgMap:  map[string]any{},
			cfgKeys: nil,
			wantErr: false,
		},
		{
			name:      "with env prefix",
			envPrefix: "pre",
			cfgMap:    map[string]any{},
			wantErr:   false,
		},
		{
			name:    "non struct pointer skipped",
			cfgMap:  map[string]any{"k": 42},
			cfgKeys: []string{"k"},
			wantErr: false,
		},
		{
			name:    "cfg group added",
			cfgMap:  map[string]any{"ns.mod": &testDaemonCfg{}},
			cfgKeys: []string{"ns.mod"},
			wantErr: false,
		},
		{
			name:      "env prefix with cfg group",
			envPrefix: "pre",
			cfgMap:    map[string]any{"ns.mod": &testDaemonCfg{}},
			cfgKeys:   []string{"ns.mod"},
			wantErr:   false,
		},
		{
			name:    "duplicate long name errors",
			cfgMap:  map[string]any{"bad": &dupTagCfg{}},
			cfgKeys: []string{"bad"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := createOptions()
			opts.envPrefix = tc.envPrefix

			p, err := buildFlagParser(&opts, tc.cfgMap, tc.cfgKeys)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, p)
		})
	}
}

// ── 配置文件加载 / 校验 ─────────────────────────────────────────────────────

type loadCfg struct {
	Name string `yaml:"name" json:"name"`
	Num  int    `yaml:"num"  json:"num"`
}

func TestLoadCfgFromFile(t *testing.T) {
	tests := []struct {
		name     string
		cfgPath  func(t *testing.T) string
		cfgMap   map[string]any
		cfgKeys  []string
		readErr  bool
		wantErr  string
		wantName string
		wantNum  int
	}{
		{
			name:    "empty path",
			cfgPath: func(*testing.T) string { return "" },
			cfgMap:  map[string]any{"t": &loadCfg{}},
			cfgKeys: []string{"t"},
		},
		{
			name:    "file not exists",
			cfgPath: func(t *testing.T) string { return filepath.Join(t.TempDir(), "nope.yaml") },
			cfgMap:  map[string]any{"t": &loadCfg{}},
			cfgKeys: []string{"t"},
			wantErr: "cfg file not exists",
		},
		{
			name:    "read error",
			cfgPath: func(t *testing.T) string { return writeCfgFile(t, "t: {}") },
			cfgMap:  map[string]any{"t": &loadCfg{}},
			cfgKeys: []string{"t"},
			readErr: true,
			wantErr: "read cfg file failed",
		},
		{
			name:    "parse error",
			cfgPath: func(t *testing.T) string { return writeCfgFile(t, "t: [") },
			cfgMap:  map[string]any{"t": &loadCfg{}},
			cfgKeys: []string{"t"},
			wantErr: "parse cfg file failed",
		},
		{
			name:    "invalid cfg name",
			cfgPath: func(t *testing.T) string { return writeCfgFile(t, "t: 1") },
			cfgMap:  map[string]any{"": &loadCfg{}},
			cfgKeys: []string{""},
			wantErr: "invalid cfg name",
		},
		{
			name:    "find cfg in yaml failed",
			cfgPath: func(t *testing.T) string { return writeCfgFile(t, "x: scalar\n") },
			cfgMap:  map[string]any{"x.y": &loadCfg{}},
			cfgKeys: []string{"x.y"},
			wantErr: "find cfg name in yaml failed",
		},
		{
			name:    "cfg absent from file is skipped",
			cfgPath: func(t *testing.T) string { return writeCfgFile(t, "other: 1\n") },
			cfgMap:  map[string]any{"t": &loadCfg{}},
			cfgKeys: []string{"t"},
		},
		{
			name:    "unmarshal error",
			cfgPath: func(t *testing.T) string { return writeCfgFile(t, "t:\n  name: [1, 2]\n") },
			cfgMap:  map[string]any{"t": &loadCfg{}},
			cfgKeys: []string{"t"},
			wantErr: "unmarshal cfg failed",
		},
		{
			name:     "success fills values",
			cfgPath:  func(t *testing.T) string { return writeCfgFile(t, "t:\n  name: hello\n  num: 42\n") },
			cfgMap:   map[string]any{"t": &loadCfg{}},
			cfgKeys:  []string{"t"},
			wantName: "hello",
			wantNum:  42,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.readErr {
				old := readFile
				readFile = func(string) ([]byte, error) { return nil, errBoom }
				defer func() { readFile = old }()
			}

			opts := createOptions()
			opts.CfgPath = tc.cfgPath(t)

			err := loadCfgFromFile(&opts, tc.cfgMap, tc.cfgKeys)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)

			if tc.wantName != "" {
				cfg := tc.cfgMap["t"].(*loadCfg)
				assert.Equal(t, tc.wantName, cfg.Name)
				assert.Equal(t, tc.wantNum, cfg.Num)
			}
		})
	}
}

func TestValidateCfg(t *testing.T) {
	tests := []struct {
		name    string
		cfgMap  map[string]any
		cfgKeys []string
		wantErr bool
	}{
		{"nil map", nil, nil, false},
		{"non struct pointer skipped", map[string]any{"a": 42}, []string{"a"}, false},
		{"valid", map[string]any{"a": &testDaemonCfg{Name: "x"}}, []string{"a"}, false},
		{"invalid required field", map[string]any{"a": &testDaemonCfg{}}, []string{"a"}, true},
		{"key missing from map", map[string]any{}, []string{"ghost"}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCfg(tc.cfgMap, tc.cfgKeys)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "invalid cfg")
				return
			}
			require.NoError(t, err)
		})
	}
}

// ── options ─────────────────────────────────────────────────────────────────

func TestCloneLoggerCreator(t *testing.T) {
	structCreator := &fakeLoggerCreator{}
	nonStruct := &sliceLoggerCreator{}

	tests := []struct {
		name    string
		creator LoggerCreator
		wantNil bool
		want    any
	}{
		{"nil interface", nil, true, nil},
		{"typed nil pointer", (*sliceLoggerCreator)(nil), true, nil},
		{"pointer to non struct", nonStruct, false, nonStruct},
		{"struct pointer is copied", structCreator, false, &fakeLoggerCreator{}},
		{"value is converted to pointer", valueLoggerCreator{}, false, &valueLoggerCreator{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := booterOption{loggerCreator: tc.creator}
			got := o.cloneLoggerCreator()

			if tc.wantNil {
				assert.Nil(t, got)
				return
			}
			assert.IsType(t, tc.want, got)
			if tc.want == structCreator {
				assert.NotSame(t, structCreator, got)
			}
		})
	}
}

func TestCreateOptions(t *testing.T) {
	creator := &fakeLoggerCreator{}
	var (
		created Daemon
		typed   *testDaemon
	)

	tests := []struct {
		name   string
		opts   []Option
		verify func(t *testing.T, o booterOption)
	}{
		{
			name: "defaults",
			verify: func(t *testing.T, o booterOption) {
				assert.Equal(t, "log", o.loggerCfgKey)
				assert.NotNil(t, o.loggerCreator)
				assert.Equal(t, 10*time.Second, o.daemonStopTimeout)
				assert.Empty(t, o.CfgPath)
				assert.Empty(t, o.envPrefix)
				assert.NotNil(t, o.onCreated)
			},
		},
		{
			name: "CfgPath",
			opts: []Option{CfgPath("/x.yaml")},
			verify: func(t *testing.T, o booterOption) {
				assert.Equal(t, "/x.yaml", o.CfgPath)
			},
		},
		{
			name: "EnvPrefix",
			opts: []Option{EnvPrefix("pre")},
			verify: func(t *testing.T, o booterOption) {
				assert.Equal(t, "pre", o.envPrefix)
			},
		},
		{
			name: "WithLoggerCreator",
			opts: []Option{WithLoggerCreator("mylog", creator)},
			verify: func(t *testing.T, o booterOption) {
				assert.Equal(t, "mylog", o.loggerCfgKey)
				assert.Same(t, creator, o.loggerCreator)
			},
		},
		{
			name: "OnCreated",
			opts: []Option{OnCreated("d1", func(context.Context, Daemon) { created = &testDaemon{} })},
			verify: func(t *testing.T, o booterOption) {
				require.Contains(t, o.onCreated, DaemonType("d1"))
				o.onCreated["d1"](context.Background(), &testDaemon{})
				assert.NotNil(t, created)
			},
		},
		{
			// 泛型版本: 回调直接声明具体类型, 不用再断言
			name: "OnCreated with concrete type",
			opts: []Option{OnCreated("d2", func(_ context.Context, d *testDaemon) { typed = d })},
			verify: func(t *testing.T, o booterOption) {
				d := &testDaemon{cfg: testDaemonCfg{Name: "typed"}}
				o.onCreated["d2"](context.Background(), d)
				assert.Same(t, d, typed)
			},
		},
		{
			name: "DaemonStopTimeout positive",
			opts: []Option{DaemonStopTimeout(time.Second)},
			verify: func(t *testing.T, o booterOption) {
				assert.Equal(t, time.Second, o.daemonStopTimeout)
			},
		},
		{
			name: "DaemonStopTimeout non positive keeps default",
			opts: []Option{DaemonStopTimeout(0), DaemonStopTimeout(-time.Second)},
			verify: func(t *testing.T, o booterOption) {
				assert.Equal(t, 10*time.Second, o.daemonStopTimeout)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := createOptions(tc.opts...)
			tc.verify(t, o)
		})
	}
}

func TestOnCreatedTypeMismatch(t *testing.T) {
	tests := []struct {
		name   string
		hook   Option
		daemon Daemon
	}{
		{
			name:   "concrete type mismatch",
			hook:   OnCreated("d1", func(context.Context, *testDaemon) {}),
			daemon: &plainDaemon{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := createOptions(tc.hook)

			recovered := func() (p any) {
				defer func() { p = recover() }()
				o.onCreated["d1"](context.Background(), tc.daemon)
				return nil
			}()

			require.NotNil(t, recovered, "type mismatch must panic instead of silently skipping the hook")
			assert.Contains(t, fmt.Sprint(recovered), "on created hook of d1")
		})
	}
}

func TestWithLoggerCreatorPanics(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		creator LoggerCreator
	}{
		{"empty cfg key", "", &fakeLoggerCreator{}},
		{"nil", "log", nil},
		{"typed nil", "log", (*fakeLoggerCreator)(nil)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Panics(t, func() { WithLoggerCreator(tc.key, tc.creator) })
		})
	}
}

// ── 错误类型 ───────────────────────────────────────────────────────────────

func TestErrorTypes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"daemonFailedError", daemonFailedError{daemon: "d1"}, "daemon failed: d1"},
		{"daemonDoneError", daemonDoneError{daemon: "d1"}, "daemon done: d1"},
		{"signalError", signalError{signal: syscall.SIGTERM}, syscall.SIGTERM.String()},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.err.Error())
		})
	}
}

// ── 信号 ───────────────────────────────────────────────────────────────────

func TestIsSignaled(t *testing.T) {
	otherCause, cancelOther := context.WithCancelCause(context.Background())
	cancelOther(errBoom)

	sigCause, cancelSig := context.WithCancelCause(context.Background())
	cancelSig(signalError{syscall.SIGTERM})

	tests := []struct {
		name         string
		ctx          context.Context
		wantSignaled bool
		wantSignal   os.Signal
	}{
		{"background", context.Background(), false, nil},
		{"other cause", otherCause, false, nil},
		{"signal cause", sigCause, true, syscall.SIGTERM},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			signaled, sig := isSignaled(tc.ctx)
			assert.Equal(t, tc.wantSignaled, signaled)
			assert.Equal(t, tc.wantSignal, sig)
		})
	}
}

// ── watchSignals (真实实现) ────────────────────────────────────────────────

func TestWatchSignals(t *testing.T) {
	t.Run("signal cancels ctx", func(t *testing.T) {
		old := newSignalChan
		defer func() { newSignalChan = old }()

		sigCh := make(chan os.Signal, 1)
		sigCh <- syscall.SIGTERM
		newSignalChan = func() chan os.Signal { return sigCh }

		ctx, cancel := context.WithCancelCause(context.Background())
		stop := watchSignals(ctx, cancel)
		defer stop()

		<-ctx.Done()
		se, ok := errors.AsType[signalError](context.Cause(ctx))
		require.True(t, ok)
		assert.Equal(t, syscall.SIGTERM, se.signal)
	})

	t.Run("ctx done stops watcher", func(t *testing.T) {
		old := newSignalChan
		defer func() { newSignalChan = old }()

		sigCh := make(chan os.Signal, 1)
		newSignalChan = func() chan os.Signal { return sigCh }

		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(errBoom)

		stop := watchSignals(ctx, cancel)
		stop()

		// 事后信号既不得被消费导致 panic, 也不得改写 cause
		sigCh <- syscall.SIGTERM
		assert.ErrorIs(t, context.Cause(ctx), errBoom)
	})
}

// ── preParseFlagsAndPrintHelpVersion / os.Exit 分支 ────────────────────────

func TestPreParseFlagsAndPrintHelpVersion(t *testing.T) {
	withArgs(t, "prog")

	t.Run("returns cfg path", func(t *testing.T) {
		b := New()
		opts := createOptions(nopLoggerOpt())
		opts.CfgPath = "/tmp/x.yaml"

		assert.Equal(t, "/tmp/x.yaml", b.preParseFlagsAndPrintHelpVersion(opts, nil))
	})

	t.Run("bad cfg tag panics", func(t *testing.T) {
		b := New()
		opts := createOptions(nopLoggerOpt())
		ac := NewAdditionalCfg("bad", &dupTagCfg{})

		assert.Panics(t, func() { b.preParseFlagsAndPrintHelpVersion(opts, []AdditionalCfg{ac}) })
	})
}

const exitHelperEnv = "BOOT_TEST_EXIT_HELPER"

// TestExitHelperProcess 只在子进程中执行, 覆盖 os.Exit 分支
func TestExitHelperProcess(t *testing.T) {
	mode := os.Getenv(exitHelperEnv)
	if mode == "" {
		t.Skip("only runs as a child process")
	}

	args := []string{"prog"}
	switch mode {
	case "help":
		args = append(args, "-h")
	case "badflag":
		args = append(args, "--no-such-flag")
	case "version":
		args = append(args, "-v")
	}
	os.Args = args

	b := New()
	_ = b.preParseFlagsAndPrintHelpVersion(createOptions(nopLoggerOpt()), nil)

	os.Exit(3) // 不该走到这里
}

func TestPreParseExitPaths(t *testing.T) {
	tests := []struct {
		mode     string
		wantCode int
		wantOut  string
	}{
		{"help", 0, ""},
		{"badflag", 1, ""},
		{"version", 0, "version:"},
	}

	for _, tc := range tests {
		t.Run(tc.mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=TestExitHelperProcess")
			cmd.Env = append(os.Environ(), exitHelperEnv+"="+tc.mode)
			out, err := cmd.CombinedOutput()

			var exitErr *exec.ExitError
			code := 0
			if errors.As(err, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tc.wantCode, code, "output: %s", out)
			if tc.wantOut != "" {
				assert.Contains(t, string(out), tc.wantOut)
			}
		})
	}
}

// ── parseFlagsAndLoadCfg ───────────────────────────────────────────────────

func TestParseFlagsAndLoadCfg(t *testing.T) {
	tests := []struct {
		name      string
		prepare   func(b *Booter)
		opts      []Option
		args      []string
		wantPanic bool
	}{
		{
			name:      "missing cfg file panics",
			opts:      []Option{nopLoggerOpt(), CfgPath("/no/such/file.yaml")},
			args:      []string{"prog"},
			wantPanic: true,
		},
		{
			name: "bad cfg tag panics",
			prepare: func(b *Booter) {
				b.RegCfg("bad", &dupTagCfg{})
			},
			opts:      []Option{nopLoggerOpt()},
			args:      []string{"prog"},
			wantPanic: true,
		},
		{
			name: "invalid cfg panics",
			prepare: func(b *Booter) {
				b.RegCfg("c", &testDaemonCfg{})
			},
			opts:      []Option{nopLoggerOpt()},
			args:      []string{"prog"},
			wantPanic: true,
		},
		{
			name: "success",
			opts: []Option{nopLoggerOpt()},
			args: []string{"prog"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			if tc.prepare != nil {
				tc.prepare(b)
			}
			withArgs(t, tc.args...)

			if tc.wantPanic {
				assert.Panics(t, func() { b.parseFlagsAndLoadCfg(tc.opts...) })
				return
			}

			opts, cfgMap := b.parseFlagsAndLoadCfg(tc.opts...)
			assert.Equal(t, "log", opts.loggerCfgKey)
			assert.Contains(t, cfgMap, "log")
		})
	}
}

func TestLoadCfgFromFlagsAndEnv(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		withArgs(t, "prog")
		opts := createOptions(nopLoggerOpt())
		p, err := buildFlagParser(&opts, map[string]any{}, nil)
		require.NoError(t, err)

		assert.NotPanics(t, func() { loadCfgFromFlagsAndEnv(p) })
	})

	t.Run("parse error panics", func(t *testing.T) {
		withArgs(t, "prog", "--no-such-flag")
		opts := createOptions(nopLoggerOpt())
		p, err := buildFlagParser(&opts, map[string]any{}, nil)
		require.NoError(t, err)

		assert.Panics(t, func() { loadCfgFromFlagsAndEnv(p) })
	})
}

func TestBuildLogger(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		l := buildLogger(&booterOption{loggerCreator: &fakeLoggerCreator{}})
		assert.Equal(t, zerolog.Nop().GetLevel(), l.GetLevel())
	})

	t.Run("creator error panics", func(t *testing.T) {
		assert.Panics(t, func() {
			buildLogger(&booterOption{loggerCreator: &fakeLoggerCreator{err: errBoom}})
		})
	})
}

// ── daemon 生命周期 ────────────────────────────────────────────────────────

func TestCreateDaemons(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(b *Booter)
		wantErr string
		wantLen int
	}{
		{name: "empty"},
		{
			name: "creates every daemon",
			prepare: func(b *Booter) {
				b.Reg[any]("d1", func() Daemon { return &plainDaemon{} }, nil)
				b.Reg[any]("d2", func() Daemon { return &testDaemon{} }, nil)
			},
			wantLen: 2,
		},
		{
			name:    "nil daemon errors",
			prepare: func(b *Booter) { b.Reg[any]("d1", func() Daemon { return (*testDaemon)(nil) }, nil) },
			wantErr: "nil daemon",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			if tc.prepare != nil {
				tc.prepare(b)
			}

			err := b.createDaemons()
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Len(t, b.daemonsMap, tc.wantLen)
		})
	}
}

func TestConfigureDaemons(t *testing.T) {
	tests := []struct {
		name       string
		prepare    func(b *Booter)
		cancelCtx  bool
		wantErr    string
		wantCfgNum int
	}{
		{
			name:      "canceled ctx",
			prepare:   func(b *Booter) { b.Reg[any]("d1", func() Daemon { return &plainDaemon{} }, nil) },
			cancelCtx: true,
			wantErr:   "context canceled",
		},
		{
			name:    "daemon without cfg",
			prepare: func(b *Booter) { b.Reg[any]("d1", func() Daemon { return &plainDaemon{} }, nil) },
		},
		{
			name: "daemon with cfg",
			prepare: func(b *Booter) {
				b.Reg[testDaemonCfg]("d1", func() Daemon { return &testDaemon{} }, func() testDaemonCfg {
					return testDaemonCfg{Num: 9}
				})
			},
			wantCfgNum: 9,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			tc.prepare(b)
			require.NoError(t, b.createDaemons())

			l := zerolog.Nop()
			opts := createOptions(nopLoggerOpt())
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if tc.cancelCtx {
				cancel(errBoom)
			}

			cfgMap, _ := b.buildCfgMap(&opts, nil, false)
			err := b.configureDaemons(ctx, cfgMap, &opts, &l)

			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)

			if tc.wantCfgNum != 0 {
				d := b.daemonsMap["d1"].d
				assert.Equal(t, tc.wantCfgNum, d.(*testDaemon).cfg.Num)
			}
		})
	}

	t.Run("onCreated is invoked", func(t *testing.T) {
		b := New()
		b.Reg[any]("d1", func() Daemon { return &plainDaemon{} }, nil)
		require.NoError(t, b.createDaemons())

		var called bool
		l := zerolog.Nop()
		opts := createOptions(OnCreated("d1", func(context.Context, Daemon) { called = true }))

		cfgMap, _ := b.buildCfgMap(&opts, nil, false)
		require.NoError(t, b.configureDaemons(context.Background(), cfgMap, &opts, &l))
		assert.True(t, called)
	})
}

func TestInitDaemons(t *testing.T) {
	tests := []struct {
		name      string
		daemon    Daemon
		cancelCtx bool
		wantErr   string
		wantInit  bool
	}{
		{
			name:      "canceled ctx",
			daemon:    &testDaemon{},
			cancelCtx: true,
			wantErr:   "context canceled",
		},
		{
			name:     "no initializer",
			daemon:   &plainDaemon{},
			wantInit: false,
		},
		{
			name:     "init ok",
			daemon:   &testDaemon{},
			wantInit: true,
		},
		{
			name:     "init error",
			daemon:   &testDaemon{initFn: func(context.Context) error { return errBoom }},
			wantErr:  "init daemon failed",
			wantInit: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			b.daemonTypes = []DaemonType{"d1"}
			b.daemonsMap = map[DaemonType]*daemonInfo{"d1": {d: tc.daemon, done: make(chan struct{})}}

			l := zerolog.Nop()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if tc.cancelCtx {
				cancel(errBoom)
			}

			err := b.initDaemons(ctx, &l)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			if d, ok := tc.daemon.(*testDaemon); ok {
				assert.Equal(t, tc.wantInit, d.initSeen)
			}
		})
	}
}

func TestRunDaemons(t *testing.T) {
	tests := []struct {
		name     string
		runFns   []func(context.Context) error
		cancel   func(context.CancelCauseFunc)
		stopping bool
		wantErr  []string
	}{
		{
			name:    "daemon done is reported",
			runFns:  []func(context.Context) error{func(context.Context) error { return nil }},
			wantErr: []string{"daemon done, should not happen"},
		},
		{
			name:    "daemon failed is reported",
			runFns:  []func(context.Context) error{func(context.Context) error { return errBoom }},
			wantErr: []string{"daemon failed: d1"},
		},
		{
			name: "done cancels sibling",
			runFns: []func(context.Context) error{
				func(context.Context) error { return nil },
				blockUntilDone,
			},
			wantErr: []string{"daemon done, should not happen"},
		},
		{
			name: "failed cancels sibling",
			runFns: []func(context.Context) error{
				func(context.Context) error { return errBoom },
				blockUntilDone,
			},
			wantErr: []string{"daemon failed: d1"},
		},
		{
			name:   "signaled returns nil",
			runFns: []func(context.Context) error{blockUntilDone},
			cancel: func(cancel context.CancelCauseFunc) { cancel(signalError{syscall.SIGTERM}) },
		},
		{
			name: "plain cause is reported",
			// e != nil 且 cause 是普通错误, 走 cause != nil 分支
			runFns:  []func(context.Context) error{func(ctx context.Context) error { <-ctx.Done(); return errBoom }},
			cancel:  func(cancel context.CancelCauseFunc) { cancel(errors.New("plain cause")) },
			wantErr: []string{"plain cause"},
		},
		{
			name:     "stopping skips start",
			runFns:   []func(context.Context) error{blockUntilDone},
			stopping: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			l := zerolog.Nop()
			opts := createOptions()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)

			b.daemonsMap = map[DaemonType]*daemonInfo{}
			for i, fn := range tc.runFns {
				typ := DaemonType("d" + strconv.Itoa(i+1))
				b.daemonTypes = append(b.daemonTypes, typ)
				b.daemonsMap[typ] = &daemonInfo{
					d:    &testDaemon{runFn: fn},
					done: make(chan struct{}),
				}
			}
			b.stopping.Store(tc.stopping)

			if tc.cancel != nil {
				tc.cancel(cancel)
			}

			err := b.runDaemons(ctx, &opts, &l)
			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range tc.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestStopDaemons(t *testing.T) {
	t.Run("already stopping returns immediately", func(t *testing.T) {
		b := New()
		b.stopping.Store(true)
		start := time.Now()
		b.stopDaemons(errBoom, time.Second)
		assert.Less(t, time.Since(start), time.Second)
	})

	t.Run("stops in reverse order and honors timeout", func(t *testing.T) {
		b := New()
		var order []DaemonType
		b.daemonTypes = []DaemonType{"d1", "d2"}
		b.daemonsMap = map[DaemonType]*daemonInfo{
			"d1": {done: make(chan struct{})},
			"d2": {done: make(chan struct{})},
		}
		// 记录 cancel 顺序
		b.daemonsMap["d1"].cancel = func(error) { order = append(order, "d1") }
		b.daemonsMap["d2"].cancel = func(error) { order = append(order, "d2") }
		close(b.daemonsMap["d2"].done) // d2 立刻结束, d1 走超时分支

		start := time.Now()
		b.stopDaemons(errBoom, 20*time.Millisecond)
		elapsed := time.Since(start)

		assert.Equal(t, []DaemonType{"d2", "d1"}, order, "按注册的逆序停止")
		assert.GreaterOrEqual(t, elapsed, 20*time.Millisecond, "d1 未退出, 必须等超时")
	})
}

// ── Boot ───────────────────────────────────────────────────────────────────

func TestBoot(t *testing.T) {
	const (
		cancelNever     = iota // 不发信号
		cancelUpfront          // Boot 一开始就发信号
		cancelOnCreated        // createDaemons 成功后发信号
		cancelAfterInit        // 启动完成后异步发信号
		cancelExternal         // 启动完成后从外部 cancel Boot 的 ctx (非信号)
	)

	// 由需要"等 daemon 真的进入 Run"的用例关闭, 避免用 sleep 赌时序
	var started chan struct{}

	tests := []struct {
		name      string
		prepare   func(b *Booter) []Option
		cancelAt  int
		wantErr   string
		wantErrIs error
	}{
		{
			name: "createDaemons error is wrapped",
			prepare: func(b *Booter) []Option {
				b.Reg[any]("d1", func() Daemon { return (*testDaemon)(nil) }, nil)
				return []Option{nopLoggerOpt()}
			},
			wantErr: "create daemons failed",
		},
		{
			name: "signaled during createDaemons returns nil",
			prepare: func(b *Booter) []Option {
				b.Reg[any]("d1", func() Daemon { return &plainDaemon{} }, nil)
				return []Option{nopLoggerOpt()}
			},
			cancelAt: cancelUpfront,
		},
		{
			name: "initDaemons error is wrapped",
			prepare: func(b *Booter) []Option {
				b.Reg[any]("d1", func() Daemon {
					return &testDaemon{initFn: func(context.Context) error { return errBoom }}
				}, nil)
				return []Option{nopLoggerOpt()}
			},
			wantErr: "init daemons failed",
		},
		{
			name: "signaled during initDaemons returns nil",
			prepare: func(b *Booter) []Option {
				b.Reg[any]("d1", func() Daemon { return &plainDaemon{} }, nil)
				return []Option{nopLoggerOpt()}
			},
			cancelAt: cancelOnCreated,
		},
		{
			name: "daemon done is reported",
			prepare: func(b *Booter) []Option {
				b.Reg[any]("d1", func() Daemon {
					return &plainDaemon{runFn: func(context.Context) error { return nil }}
				}, nil)
				return []Option{nopLoggerOpt()}
			},
			wantErr: "daemon done, should not happen",
		},
		{
			name: "signal after init returns nil",
			prepare: func(b *Booter) []Option {
				b.Reg[any]("d1", func() Daemon {
					return &plainDaemon{runFn: func(ctx context.Context) error {
						close(started)
						<-ctx.Done()
						return nil
					}}
				}, nil)
				return []Option{nopLoggerOpt()}
			},
			cancelAt: cancelAfterInit,
		},
		{
			// 外部 cancel(非信号) 时 daemon 的 Run 会返回 nil, 不能当成 "daemon done"
			name: "external cancel returns ctx error",
			prepare: func(b *Booter) []Option {
				b.Reg[any]("d1", func() Daemon {
					return &plainDaemon{runFn: func(ctx context.Context) error {
						close(started)
						<-ctx.Done()
						return nil
					}}
				}, nil)
				return []Option{nopLoggerOpt()}
			},
			cancelAt:  cancelExternal,
			wantErrIs: context.Canceled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withArgs(t, "prog")

			bootCtx, cancelBoot := context.WithCancel(t.Context())
			defer cancelBoot()

			ready := make(chan context.CancelCauseFunc, 1)
			old := watchSignals
			defer func() { watchSignals = old }()

			if tc.cancelAt == cancelUpfront {
				watchSignals = stubWatch(func(_ context.Context, cancel context.CancelCauseFunc) {
					cancel(signalError{syscall.SIGTERM})
				})
			} else {
				watchSignals = stubWatch(func(_ context.Context, cancel context.CancelCauseFunc) { ready <- cancel })
			}

			started = make(chan struct{})

			b := New()
			opts := tc.prepare(b)
			switch tc.cancelAt {
			case cancelOnCreated:
				opts = append(opts, OnCreated("d1", func(context.Context, Daemon) {
					(<-ready)(signalError{syscall.SIGTERM})
				}))
			case cancelAfterInit:
				go func() {
					cancel := <-ready
					<-started // 等 daemon 真的进入 Run, 不用 sleep 赌时序
					cancel(signalError{syscall.SIGTERM})
				}()
			case cancelExternal:
				go func() {
					<-ready
					<-started
					cancelBoot()
				}()
			}

			done := make(chan error, 1)
			go func() { done <- b.Boot(bootCtx, opts...) }()

			select {
			case err := <-done:
				switch {
				case tc.wantErrIs != nil:
					require.ErrorIs(t, err, tc.wantErrIs)
					assert.NotContains(t, err.Error(), "daemon done, should not happen")
				case tc.wantErr != "":
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.wantErr)
				default:
					require.NoError(t, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Boot did not return")
			}
		})
	}
	t.Run("configureDaemons non-signal error is wrapped", func(t *testing.T) {
		withArgs(t, "prog")

		old := watchSignals
		watchSignals = stubWatch(func(_ context.Context, cancel context.CancelCauseFunc) {
			cancel(errBoom) // 非信号取消
		})
		defer func() { watchSignals = old }()

		b := New()
		b.Reg[any]("d1", func() Daemon { return &plainDaemon{} }, nil)

		err := b.Boot(t.Context(), nopLoggerOpt())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "configure daemons failed")
	})

	t.Run("signaled between init and run returns nil", func(t *testing.T) {
		withArgs(t, "prog")

		ready := make(chan context.CancelCauseFunc, 1)
		old := watchSignals
		watchSignals = stubWatch(func(_ context.Context, cancel context.CancelCauseFunc) { ready <- cancel })
		defer func() { watchSignals = old }()

		b := New()
		b.Reg[any]("d1", func() Daemon {
			return &testDaemon{initFn: func(context.Context) error {
				(<-ready)(signalError{syscall.SIGTERM})
				return nil
			}}
		}, nil)

		require.NoError(t, b.Boot(t.Context(), nopLoggerOpt()))
	})
}

func stubWatch(fn func(context.Context, context.CancelCauseFunc)) func(context.Context, context.CancelCauseFunc) func() {
	return func(ctx context.Context, cancel context.CancelCauseFunc) func() {
		if fn != nil {
			fn(ctx, cancel)
		}
		return func() {}
	}
}

// ── 包级包装 ───────────────────────────────────────────────────────────────

func TestPackageLevelWrappers(t *testing.T) {
	withArgs(t, "prog")

	// 包级包装都打到 defaultBooter 上, 这里换成全新实例保证 -count=N 可重复
	old := defaultBooter
	defaultBooter = New()
	defer func() { defaultBooter = old }()

	typ := DaemonType("pkgtestdaemon")
	Reg[any](typ, func() Daemon {
		return &plainDaemon{runFn: func(context.Context) error { return errBoom }}
	}, nil)
	RegCfg("pkgtestcfg", &loadCfg{})

	assert.Contains(t, defaultBooter.daemonTypes, typ)
	assert.Contains(t, defaultBooter.additionalCfgKeys, "pkgtestcfg")

	err := Boot(t.Context(), nopLoggerOpt())
	require.Error(t, err, "daemon 立即失败, Boot 应返回错误")
	assert.Contains(t, err.Error(), "daemon failed: pkgtestdaemon")

	assert.NotNil(t, defaultBooter.Get[Daemon](typ))
}

// ── ctx 传递 ───────────────────────────────────────────────────────────────

func TestFromCtx(t *testing.T) {
	b := New()

	t.Run("round trip", func(t *testing.T) {
		require.Same(t, b, FromCtx(WithCtx(t.Context(), b)))
	})

	t.Run("inner value wins", func(t *testing.T) {
		outer := WithCtx(t.Context(), New())
		inner := WithCtx(outer, b)

		require.Same(t, b, FromCtx(inner))
		require.NotSame(t, b, FromCtx(outer), "the outer context must keep its own booter")
	})

	t.Run("missing booter panics", func(t *testing.T) {
		require.Panics(t, func() { FromCtx(t.Context()) })
	})
}

func TestBootInjectsBooterIntoDaemonCtx(t *testing.T) {
	withArgs(t, "prog")

	var initBooter, runBooter *Booter
	typ := DaemonType("ctxdaemon")

	b := New()
	b.Reg[any](typ, func() Daemon {
		return &testDaemon{
			initFn: func(ctx context.Context) error { initBooter = FromCtx(ctx); return nil },
			runFn:  func(ctx context.Context) error { runBooter = FromCtx(ctx); return errBoom },
		}
	}, nil)

	require.Error(t, b.Boot(t.Context(), nopLoggerOpt()))
	require.Same(t, b, initBooter, "Init must see the booter in its context")
	require.Same(t, b, runBooter, "Run must see the booter in its context")
	require.IsType(t, &testDaemon{}, b.Get[*testDaemon](typ))
}
