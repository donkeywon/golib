package svcd

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/donkeywon/golib/boot"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ── 测试替身 ────────────────────────────────────────────────────────────────

type testCfg struct {
	Name string `yaml:"name" json:"name"`
}

type testSvc struct {
	cfg    testCfg
	initFn func(context.Context) error
}

func (s *testSvc) SetCfg(cfg testCfg) { s.cfg = cfg }

func (s *testSvc) Init(ctx context.Context) error {
	if s.initFn != nil {
		return s.initFn(ctx)
	}
	return nil
}

// otherSvc 用于覆盖 Get 的类型不匹配分支
type otherSvc struct{ testSvc }

type nopLoggerCreator struct{}

func (nopLoggerCreator) Create() (zerolog.Logger, error) { return zerolog.Nop(), nil }

type failingDaemon struct{}

func (failingDaemon) Run(context.Context) error { return errors.New("boom") }

func newTestSvcd(t *testing.T, r *Registry) *Svcd {
	t.Helper()
	return NewWithRegistry(r)
}

// ── Registry ───────────────────────────────────────────────────────────────

func TestRegistry(t *testing.T) {
	t.Run("new registry is empty", func(t *testing.T) {
		r := NewRegistry()
		assert.Empty(t, r.fqns)
		assert.Empty(t, r.creators)
		assert.Empty(t, r.cfgCreators)
		assert.Zero(t, r.version)
		assert.Same(t, defaultRegistry, DefaultRegistry())
	})

	t.Run("reg with and without cfg", func(t *testing.T) {
		r := NewRegistry()
		r.Reg[testCfg]("ns", "m", "with", func() Svc { return &testSvc{} }, func() testCfg { return testCfg{} })
		r.Reg[any]("ns", "m", "without", func() Svc { return &testSvc{} }, nil)

		assert.Equal(t, []string{"ns.m.with", "ns.m.without"}, r.fqns)
		assert.Contains(t, r.cfgCreators, "ns.m.with")
		assert.NotContains(t, r.cfgCreators, "ns.m.without")
		assert.Equal(t, uint64(2), r.version, "每次 Reg 都要 bump version")
	})

	t.Run("re-reg keeps order and bumps version", func(t *testing.T) {
		r := NewRegistry()
		creator := func() Svc { return &testSvc{} }

		r.Reg[testCfg]("ns", "m", "a", creator, func() testCfg { return testCfg{} })
		r.Reg[testCfg]("ns", "m", "a", creator, func() testCfg { return testCfg{} })

		assert.Equal(t, []string{"ns.m.a"}, r.fqns)
		assert.Equal(t, uint64(2), r.version)
	})

	t.Run("re-reg without cfg drops cfg creator", func(t *testing.T) {
		r := NewRegistry()
		r.Reg[testCfg]("ns", "m", "a", func() Svc { return &testSvc{} }, func() testCfg { return testCfg{} })
		r.Reg[any]("ns", "m", "a", func() Svc { return &testSvc{} }, nil)

		assert.NotContains(t, r.cfgCreators, "ns.m.a")
	})

	t.Run("clone is independent", func(t *testing.T) {
		r := NewRegistry()
		r.Reg[testCfg]("ns", "m", "a", func() Svc { return &testSvc{} }, func() testCfg { return testCfg{} })

		c := r.Clone()
		assert.Equal(t, r.fqns, c.fqns)
		assert.Equal(t, r.version, c.version)

		c.Reg[any]("ns", "m", "b", func() Svc { return &testSvc{} }, nil)
		assert.Len(t, r.fqns, 1, "clone 不能反污染原 registry")
		assert.Len(t, c.fqns, 2)
	})
}

func TestRegValidation(t *testing.T) {
	tests := []struct {
		name      string
		reg       func(r *Registry)
		wantPanic bool
		wantFQN   []string
	}{
		{
			name:      "nil creator",
			reg:       func(r *Registry) { r.Reg[testCfg]("ns", "m", "n", nil, nil) },
			wantPanic: true,
		},
		{
			name:      "dot in namespace",
			reg:       func(r *Registry) { r.Reg[any]("ns.x", "m", "n", func() Svc { return &testSvc{} }, nil) },
			wantPanic: true,
		},
		{
			name:      "dot in module",
			reg:       func(r *Registry) { r.Reg[any]("ns", "m.x", "n", func() Svc { return &testSvc{} }, nil) },
			wantPanic: true,
		},
		{
			name:      "dot in name",
			reg:       func(r *Registry) { r.Reg[any]("ns", "m", "n.x", func() Svc { return &testSvc{} }, nil) },
			wantPanic: true,
		},
		{
			// namespace 可以省略, FQN 退化为 module.name
			name:    "empty namespace",
			reg:     func(r *Registry) { r.Reg[any]("", "m", "n", func() Svc { return &testSvc{} }, nil) },
			wantFQN: []string{"m.n"},
		},
		{
			// namespace 和 module 都可以省略, FQN 退化为 name
			name:    "empty namespace and module",
			reg:     func(r *Registry) { r.Reg[any]("", "", "n", func() Svc { return &testSvc{} }, nil) },
			wantFQN: []string{"n"},
		},
		{
			name:      "empty module with namespace set",
			reg:       func(r *Registry) { r.Reg[any]("ns", "", "n", func() Svc { return &testSvc{} }, nil) },
			wantPanic: true,
		},
		{
			name:      "empty name",
			reg:       func(r *Registry) { r.Reg[any]("ns", "m", "", func() Svc { return &testSvc{} }, nil) },
			wantPanic: true,
		},
		{
			name: "non struct cfg",
			reg: func(r *Registry) {
				r.Reg[int]("ns", "m", "n", func() Svc { return &testSvc{} }, func() int { return 0 })
			},
			wantPanic: true,
		},
		{
			name: "valid",
			reg: func(r *Registry) {
				r.Reg[testCfg]("ns", "m", "n", func() Svc { return &testSvc{} }, func() testCfg { return testCfg{} })
			},
			wantFQN: []string{"ns.m.n"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry()

			if tc.wantPanic {
				assert.Panics(t, func() { tc.reg(r) })
				return
			}
			tc.reg(r)
			assert.Equal(t, tc.wantFQN, r.fqns)
		})
	}
}

// ── AdditionalCfgs 缓存 ────────────────────────────────────────────────────

func TestAdditionalCfgs(t *testing.T) {
	t.Run("empty registry", func(t *testing.T) {
		s := newTestSvcd(t, NewRegistry())
		assert.Empty(t, s.AdditionalCfgs())
	})

	t.Run("cache avoids recreating cfgs", func(t *testing.T) {
		r := NewRegistry()
		created := 0
		r.Reg[testCfg]("ns", "m", "n", func() Svc { return &testSvc{} }, func() testCfg {
			created++
			return testCfg{Name: "factory"}
		})
		s := newTestSvcd(t, r)

		first := s.AdditionalCfgs()
		require.Len(t, first, 1)
		require.Equal(t, 1, created)

		second := s.AdditionalCfgs()
		require.Len(t, second, 1)
		assert.Equal(t, 1, created, "缓存命中不能再调用 factory, 否则 cfg 指针会被换掉")

		// 同一批 cfg 的 setter 应用到实例上
		require.NoError(t, s.Init(context.Background()))
		assert.Equal(t, "factory", s.svcMap["ns.m.n"].(*testSvc).cfg.Name)
	})

	t.Run("reg invalidates cache", func(t *testing.T) {
		r := NewRegistry()
		created := 0
		r.Reg[testCfg]("ns", "m", "a", func() Svc { return &testSvc{} }, func() testCfg {
			created++
			return testCfg{}
		})
		s := newTestSvcd(t, r)

		assert.Len(t, s.AdditionalCfgs(), 1)
		require.Equal(t, 1, created)
		version := r.version

		r.Reg[testCfg]("ns", "m", "b", func() Svc { return &testSvc{} }, func() testCfg {
			created++
			return testCfg{}
		})
		require.NotEqual(t, version, r.version)

		assert.Len(t, s.AdditionalCfgs(), 2, "晚注册的 cfg 必须出现")
		assert.Equal(t, 3, created, "失效后 a 与 b 各重建一次")
	})

	t.Run("services without cfg are skipped", func(t *testing.T) {
		r := NewRegistry()
		r.Reg[testCfg]("ns", "m", "a", func() Svc { return &testSvc{} }, func() testCfg { return testCfg{} })
		r.Reg[any]("ns", "m", "b", func() Svc { return &testSvc{} }, nil)
		s := newTestSvcd(t, r)

		assert.Len(t, s.AdditionalCfgs(), 1)
	})
}

// ── Init ───────────────────────────────────────────────────────────────────

func TestInit(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(s *Svcd, r *Registry)
		wantErr string
		check   func(t *testing.T, s *Svcd)
	}{
		{
			name: "no services",
			check: func(t *testing.T, s *Svcd) {
				assert.Empty(t, s.svcMap)
			},
		},
		{
			name: "cfg applied through cached setter",
			prepare: func(s *Svcd, r *Registry) {
				r.Reg[testCfg]("ns", "m", "n", func() Svc { return &testSvc{} }, func() testCfg {
					return testCfg{Name: "factory"}
				})
				s.AdditionalCfgs()
			},
			check: func(t *testing.T, s *Svcd) {
				assert.Equal(t, "factory", s.svcMap["ns.m.n"].(*testSvc).cfg.Name)
			},
		},
		{
			// 没走 boot 解析时用默认 cfg 兜底
			name: "default cfg when AdditionalCfgs was not called",
			prepare: func(s *Svcd, r *Registry) {
				r.Reg[testCfg]("ns", "m", "n", func() Svc { return &testSvc{} }, func() testCfg {
					return testCfg{Name: "default"}
				})
			},
			check: func(t *testing.T, s *Svcd) {
				assert.Equal(t, "default", s.svcMap["ns.m.n"].(*testSvc).cfg.Name, "回退分支用 factory 的默认值")
			},
		},
		{
			name: "service without cfg",
			prepare: func(s *Svcd, r *Registry) {
				r.Reg[any]("ns", "m", "n", func() Svc { return &testSvc{} }, nil)
			},
			check: func(t *testing.T, s *Svcd) {
				assert.Contains(t, s.svcMap, "ns.m.n")
			},
		},
		{
			name: "nil service fails",
			prepare: func(s *Svcd, r *Registry) {
				r.Reg[any]("ns", "m", "n", func() Svc { return nil }, nil)
			},
			wantErr: "nil svc",
		},
		{
			name: "init error is wrapped and svc is not registered",
			prepare: func(s *Svcd, r *Registry) {
				r.Reg[any]("ns", "m", "n", func() Svc {
					return &testSvc{initFn: func(context.Context) error { return errors.New("boom") }}
				}, nil)
			},
			wantErr: "init svc failed",
			check: func(t *testing.T, s *Svcd) {
				assert.NotContains(t, s.svcMap, "ns.m.n", "初始化失败的服务不能对外可见")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry()
			s := newTestSvcd(t, r)
			if tc.prepare != nil {
				tc.prepare(s, r)
			}

			err := s.Init(context.Background())
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tc.check != nil {
				tc.check(t, s)
			}
		})
	}
}

// ── Get / SetCfg / Run ─────────────────────────────────────────────────────

func TestGet(t *testing.T) {
	tests := []struct {
		name      string
		prepare   func(r *Registry)
		get       func(s *Svcd)
		wantPanic bool
	}{
		{
			name:      "not exists panics",
			prepare:   func(*Registry) {},
			get:       func(s *Svcd) { s.Get[*testSvc]("ns", "m", "nope") },
			wantPanic: true,
		},
		{
			name: "wrong type panics",
			prepare: func(r *Registry) {
				r.Reg[any]("ns", "m", "n", func() Svc { return &testSvc{} }, nil)
			},
			get:       func(s *Svcd) { s.Get[*otherSvc]("ns", "m", "n") },
			wantPanic: true,
		},
		{
			name: "ok",
			prepare: func(r *Registry) {
				r.Reg[any]("ns", "m", "n", func() Svc { return &testSvc{} }, nil)
			},
			get: func(s *Svcd) {
				require.IsType(t, &testSvc{}, s.Get[*testSvc]("ns", "m", "n"))
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry()
			tc.prepare(r)
			s := newTestSvcd(t, r)
			require.NoError(t, s.Init(context.Background()))

			if tc.wantPanic {
				assert.Panics(t, func() { tc.get(s) })
				return
			}
			tc.get(s)
		})
	}
}

func TestSetCfgAndRun(t *testing.T) {
	s := newTestSvcd(t, NewRegistry())

	s.SetCfg(NewCfg())
	assert.Equal(t, Cfg{}, s.cfg)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, s.Run(ctx), context.Canceled)
}

// ── 包级 API ───────────────────────────────────────────────────────────────

func TestPackageReg(t *testing.T) {
	old := defaultRegistry
	defaultRegistry = NewRegistry()
	t.Cleanup(func() { defaultRegistry = old })

	Reg[testCfg]("pkgns", "pkgm", "pkgn", func() Svc { return &testSvc{} }, func() testCfg { return testCfg{} })
	assert.Contains(t, DefaultRegistry().fqns, "pkgns.pkgm.pkgn")
}

func TestPackageGet(t *testing.T) {
	old := defaultRegistry
	defaultRegistry = NewRegistry()
	t.Cleanup(func() { defaultRegistry = old })

	Reg[testCfg]("getns", "getm", "getn", func() Svc { return &testSvc{} }, func() testCfg { return testCfg{} })

	oldArgs := os.Args
	os.Args = []string{"prog"}
	defer func() { os.Args = oldArgs }()

	b := boot.New()
	b.Reg[any](DaemonTypeSvcd, New, nil)
	b.Reg[any]("failing", func() boot.Daemon { return failingDaemon{} }, nil)

	// failing daemon 让 Boot 快速返回, 但只要 svcd 的 Init 跑过 svcMap 就绪
	require.Error(t, b.Boot(context.Background(), boot.WithLoggerCreator("log", nopLoggerCreator{})))

	ctx := boot.WithCtx(context.Background(), b)
	require.IsType(t, &testSvc{}, Get[*testSvc](ctx, "getns", "getm", "getn"))
}

// ── 惰性初始化 / 依赖解析 ──────────────────────────────────────────────────

func TestInitOnDemandDependency(t *testing.T) {
	r := NewRegistry()
	var (
		order []string
		s     *Svcd
	)

	// a 依赖 b, 但 b 注册在 a 之后 -> 初始化 a 时按需先把 b 拉起来
	r.Reg[any]("ns", "m", "a", func() Svc {
		return &testSvc{initFn: func(context.Context) error {
			order = append(order, "a")
			_ = s.Get[*testSvc]("ns", "m", "b")
			return nil
		}}
	}, nil)
	r.Reg[any]("ns", "m", "b", func() Svc {
		return &testSvc{initFn: func(ctx context.Context) error {
			order = append(order, "b")
			return nil
		}}
	}, nil)

	s = newTestSvcd(t, r)
	require.NoError(t, s.Init(context.Background()))

	require.Equal(t, []string{"a", "b"}, order, "b 必须在 a 的 Init 里被按需拉起")
	require.Contains(t, s.svcMap, "ns.m.a")
	require.Contains(t, s.svcMap, "ns.m.b")
}

func TestInitCycleDetected(t *testing.T) {
	r := NewRegistry()
	var s *Svcd

	r.Reg[any]("ns", "m", "a", func() Svc {
		return &testSvc{initFn: func(context.Context) error {
			_ = s.Get[*testSvc]("ns", "m", "b")
			return nil
		}}
	}, nil)
	r.Reg[any]("ns", "m", "b", func() Svc {
		return &testSvc{initFn: func(context.Context) error {
			_ = s.Get[*testSvc]("ns", "m", "a")
			return nil
		}}
	}, nil)

	s = newTestSvcd(t, r)
	err := s.Init(context.Background())
	require.ErrorContains(t, err, "cycle dep: ns.m.a -> ns.m.b -> ns.m.a")
}

// svc 自己在 Init 里 recover 吞掉 abort panic, Init 仍然必须失败。
func TestInitAbortSurvivesRecover(t *testing.T) {
	r := NewRegistry()
	var s *Svcd

	r.Reg[any]("ns", "m", "a", func() Svc {
		return &testSvc{initFn: func(context.Context) error {
			defer func() { _ = recover() }() // 吞掉 abort panic
			_ = s.Get[*testSvc]("ns", "m", "missing")
			return nil
		}}
	}, nil)

	s = newTestSvcd(t, r)
	err := s.Init(context.Background())
	require.ErrorContains(t, err, "svc not registered: ns.m.missing")
}

// svc.Init panic(error) 被转成初始化失败, 不让进程崩掉。
func TestInitPanicErrorBecomesError(t *testing.T) {
	r := NewRegistry()
	r.Reg[any]("ns", "m", "a", func() Svc {
		return &testSvc{initFn: func(context.Context) error { panic(errors.New("boom")) }}
	}, nil)

	s := newTestSvcd(t, r)
	err := s.Init(context.Background())
	require.ErrorContains(t, err, "boom")
}

func TestInitPanicNonErrorRepanics(t *testing.T) {
	r := NewRegistry()
	r.Reg[any]("ns", "m", "a", func() Svc {
		return &testSvc{initFn: func(context.Context) error { panic("not an error") }}
	}, nil)

	s := newTestSvcd(t, r)
	require.PanicsWithValue(t, "not an error", func() { _ = s.Init(context.Background()) })
}
