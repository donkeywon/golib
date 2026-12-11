package taskd

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alitto/pond/v2"
	"github.com/donkeywon/golib/kvs"
	"github.com/donkeywon/golib/plugin"
	"github.com/donkeywon/golib/task"
	"github.com/donkeywon/golib/task/step"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// ── mock steps ──

const (
	quickStepType    step.Type = "quickstep"
	blockStepType    step.Type = "blockstep"
	stubbornStepType step.Type = "stubbornstep"
)

type quickStepCfg struct{}

type quickStep struct {
	kvs.Map[string, any]
}

func (q *quickStep) SetCfg(cfg any) {}

func (q *quickStep) Run(ctx context.Context) error { return nil }

type blockStepCfg struct {
	Block chan struct{}
}

// blockStep stops on ctx cancel or when Block is closed.
type blockStep struct {
	kvs.Map[string, any]
	cfg blockStepCfg
}

func (b *blockStep) SetCfg(cfg any) { b.cfg = cfg.(blockStepCfg) }

func (b *blockStep) Run(ctx context.Context) error {
	if b.cfg.Block != nil {
		select {
		case <-b.cfg.Block:
		case <-ctx.Done():
		}
	}
	return nil
}

// stubbornStep ignores ctx, only Block releases it. Used to exercise the
// shutdown-timeout path.
type stubbornStep struct {
	kvs.Map[string, any]
	cfg blockStepCfg
}

func (s *stubbornStep) SetCfg(cfg any) { s.cfg = cfg.(blockStepCfg) }

func (s *stubbornStep) Run(ctx context.Context) error {
	if s.cfg.Block != nil {
		<-s.cfg.Block
	}
	return nil
}

func TestMain(m *testing.M) {
	plugin.Reg(quickStepType, func() step.Step { return &quickStep{} }, func() quickStepCfg { return quickStepCfg{} })
	plugin.Reg(blockStepType, func() step.Step { return &blockStep{} }, func() blockStepCfg { return blockStepCfg{} })
	plugin.Reg(stubbornStepType, func() step.Step { return &stubbornStep{} }, func() blockStepCfg { return blockStepCfg{} })
	os.Exit(m.Run())
}

// ── helpers ──

func testCfg() Cfg {
	return Cfg{Size: 2, QueueSize: 8, ShutdownTimeout: time.Second}
}

// newTestTaskd builds a taskd in the "running" state: ready, usable pool, and a
// non-nil logger (Run normally sets these).
func newTestTaskd(t *testing.T) *taskd {
	t.Helper()
	l := zerolog.Nop()
	td := &taskd{
		cfg: testCfg(),
		l:   &l,
		ctx: context.Background(),
	}
	require.NoError(t, td.Init(context.Background()))
	td.ready.Store(true)
	pool := pond.NewPool(td.cfg.Size, pond.WithQueueSize(td.cfg.QueueSize))
	td.pool = pool
	t.Cleanup(func() { pool.Stop() })
	return td
}

func newQuickTaskCfg(id string) task.Cfg {
	return task.NewCfg().SetID(id).Add(quickStepType, quickStepCfg{})
}

func newBlockTaskCfg(id string, block chan struct{}) task.Cfg {
	return task.NewCfg().SetID(id).Add(blockStepType, blockStepCfg{Block: block})
}

func newStubbornTaskCfg(id string, block chan struct{}) task.Cfg {
	return task.NewCfg().SetID(id).Add(stubbornStepType, blockStepCfg{Block: block})
}

// panicTaskCfg references an unregistered step type, so task.Run panics while
// building its steps.
func panicTaskCfg(id string) task.Cfg {
	return task.NewCfg().SetID(id).Add(step.Type("unregistered-step"), nil)
}

func newTaskInfo(t *testing.T, cfg task.Cfg) *taskInfo {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &taskInfo{
		task:   plugin.CreateWithCfg[*task.Task](task.PluginTypeTask, cfg),
		ctx:    ctx,
		cancel: cancel,
	}
}

// storeTaskInfo publishes a taskInfo in the given state without going through
// submit, to drive the state machine directly.
func storeTaskInfo(t *testing.T, td *taskd, cfg task.Cfg, state TaskState) *taskInfo {
	t.Helper()
	ti := newTaskInfo(t, cfg)
	ti.state = state
	td.taskInfoMap.Store(cfg.ID, ti)
	return ti
}

func waitTaskRemoved(t *testing.T, td *taskd, id string) {
	t.Helper()
	require.Eventually(t, func() bool { return !td.IsTaskExists(id) }, 2*time.Second, 5*time.Millisecond)
}

func waitTaskState(t *testing.T, td *taskd, id string, want TaskState) {
	t.Helper()
	require.Eventually(t, func() bool {
		ti := td.getTaskInfo(id)
		return ti != nil && ti.getState() == want
	}, 2*time.Second, 5*time.Millisecond)
}

// ── TaskState / taskInfo ──

func TestTaskStateString(t *testing.T) {
	tests := []struct {
		state TaskState
		want  string
	}{
		{TaskStatePending, "pending"},
		{TaskStateRunning, "running"},
		{TaskStateStopping, "stopping"},
		{TaskStateUnknown, "unknown"},
		{TaskState(99), "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			require.Equal(t, tt.want, tt.state.String())
		})
	}
}

func TestTaskInfo_ChangeState(t *testing.T) {
	tests := []struct {
		name      string
		initial   TaskState
		from      TaskState
		to        TaskState
		wantOld   TaskState
		wantOK    bool
		wantState TaskState
	}{
		{"match transitions", TaskStateUnknown, TaskStateUnknown, TaskStatePending, TaskStateUnknown, true, TaskStatePending},
		{"mismatch reports current state", TaskStateRunning, TaskStatePending, TaskStateRunning, TaskStateRunning, false, TaskStateRunning},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ti := &taskInfo{state: tt.initial}

			old, ok := ti.changeState(tt.from, tt.to)

			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, tt.wantOld, old)
			require.Equal(t, tt.wantState, ti.getState())
		})
	}
}

// ── lifecycle ──

func TestNew(t *testing.T) {
	require.IsType(t, &taskd{}, New())
}

func TestTaskd_Init(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Cfg
		wantErr bool
	}{
		{"valid", Cfg{Size: 1, QueueSize: 1, ShutdownTimeout: time.Second}, false},
		{"invalid size", Cfg{Size: 0, QueueSize: 1, ShutdownTimeout: time.Second}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := &taskd{}
			td.SetCfg(tt.cfg)

			err := td.Init(context.Background())
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestTaskd_Run(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "canceled with idle pool",
			run: func(t *testing.T) {
				td := &taskd{cfg: testCfg()}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- td.Run(ctx) }()

				require.Eventually(t, td.ready.Load, time.Second, time.Millisecond)
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
			},
		},
		{
			name: "shutdown timeout with running task",
			run: func(t *testing.T) {
				cfg := testCfg()
				cfg.ShutdownTimeout = 10 * time.Millisecond
				td := &taskd{cfg: cfg}

				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- td.Run(ctx) }()
				require.Eventually(t, td.ready.Load, time.Second, time.Millisecond)

				block := make(chan struct{})
				defer close(block)
				_, err := td.SubmitTask(context.Background(), newStubbornTaskCfg("stubborn", block))
				require.NoError(t, err)
				waitTaskState(t, td, "stubborn", TaskStateRunning)

				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.run(t) })
	}
}

// ── submit ──

func TestTaskd_SubmitTask(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T) *taskd
		cfg      task.Cfg
		wantErr  error
		errText  string
		wantGone bool
	}{
		{
			name:    "not ready",
			setup:   func(t *testing.T) *taskd { td := newTestTaskd(t); td.ready.Store(false); return td },
			cfg:     newQuickTaskCfg("t1"),
			wantErr: ErrNotReady,
		},
		{
			name: "taskd stopping",
			setup: func(t *testing.T) *taskd {
				td := newTestTaskd(t)
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				td.ctx = ctx
				return td
			},
			cfg:     newQuickTaskCfg("t1"),
			wantErr: ErrStopping,
		},
		{
			name:    "invalid cfg",
			setup:   func(t *testing.T) *taskd { return newTestTaskd(t) },
			cfg:     task.Cfg{},
			errText: "invalid task cfg",
		},
		{
			name: "duplicate id",
			setup: func(t *testing.T) *taskd {
				td := newTestTaskd(t)
				storeTaskInfo(t, td, newQuickTaskCfg("dup"), TaskStateRunning)
				return td
			},
			cfg:     newQuickTaskCfg("dup"),
			wantErr: ErrTaskAlreadyExists,
		},
		{
			name:     "success",
			setup:    func(t *testing.T) *taskd { return newTestTaskd(t) },
			cfg:      newQuickTaskCfg("ok"),
			wantGone: true,
		},
		{
			name: "create task panics",
			setup: func(t *testing.T) *taskd {
				plugin.Reg(task.PluginTypeTask, func() *task.Task { panic("creator boom") }, task.NewCfg)
				t.Cleanup(func() { plugin.Reg(task.PluginTypeTask, task.New, task.NewCfg) })
				return newTestTaskd(t)
			},
			cfg:     newQuickTaskCfg("boom"),
			errText: "create task failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := tt.setup(t)

			_, err := td.SubmitTask(context.Background(), tt.cfg)

			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.errText != "":
				require.ErrorContains(t, err, tt.errText)
			default:
				require.NoError(t, err)
			}
			if tt.wantGone {
				waitTaskRemoved(t, td, tt.cfg.ID)
			}
		})
	}
}

func TestTaskd_SubmitTaskAndWait(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		td := newTestTaskd(t)

		_, err := td.SubmitTaskAndWait(context.Background(), newQuickTaskCfg("w1"))

		require.NoError(t, err)
		require.False(t, td.IsTaskExists("w1"), "sync task must be cleaned up")
	})

	t.Run("caller ctx canceled", func(t *testing.T) {
		td := newTestTaskd(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := td.SubmitTaskAndWait(ctx, newQuickTaskCfg("w2"))

		require.ErrorIs(t, err, context.Canceled)
		require.False(t, td.IsTaskExists("w2"))
	})

	t.Run("canceled by taskd shutdown", func(t *testing.T) {
		td := newTestTaskd(t)
		tdCtx, stopTd := context.WithCancel(context.Background())
		defer stopTd()
		td.ctx = tdCtx

		block := make(chan struct{})
		defer close(block)

		done := make(chan error, 1)
		go func() {
			_, err := td.SubmitTaskAndWait(context.Background(), newBlockTaskCfg("sync1", block))
			done <- err
		}()

		waitTaskState(t, td, "sync1", TaskStateRunning)
		stopTd() // daemon shutdown must cancel the sync task instead of waiting for ShutdownTimeout

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("sync task keeps running after taskd shutdown")
		}
	})

	t.Run("task panics", func(t *testing.T) {
		td := newTestTaskd(t)

		_, err := td.SubmitTaskAndWait(context.Background(), panicTaskCfg("p1"))

		require.Error(t, err)
		require.False(t, td.IsTaskExists("p1"))
	})
}

// ── stop ──

func TestTaskd_StopTask(t *testing.T) {
	tests := []struct {
		name          string
		setup         func(t *testing.T) (*taskd, *taskInfo)
		wantErr       error
		errText       string
		wantExists    bool
		wantCancel    bool
		wantRemoved   bool
		wantStopState TaskState
	}{
		{
			name: "not ready",
			setup: func(t *testing.T) (*taskd, *taskInfo) {
				td := newTestTaskd(t)
				td.ready.Store(false)
				return td, nil
			},
			wantErr: ErrNotReady,
		},
		{
			name: "taskd stopping",
			setup: func(t *testing.T) (*taskd, *taskInfo) {
				td := newTestTaskd(t)
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				td.ctx = ctx
				return td, nil
			},
			wantErr: ErrStopping,
		},
		{
			name:    "not exists",
			setup:   func(t *testing.T) (*taskd, *taskInfo) { return newTestTaskd(t), nil },
			wantErr: ErrTaskNotExists,
		},
		{
			name: "unknown state is dropped",
			setup: func(t *testing.T) (*taskd, *taskInfo) {
				td := newTestTaskd(t)
				return td, storeTaskInfo(t, td, newQuickTaskCfg("s1"), TaskStateUnknown)
			},
			wantCancel:  true,
			wantRemoved: true,
		},
		{
			// The task is still sitting in the pond queue, so the entry must stay
			// until the worker drains it, otherwise the same ID can be resubmitted
			// while the old taskInfo is still alive.
			name: "pending stays until the worker drains it",
			setup: func(t *testing.T) (*taskd, *taskInfo) {
				td := newTestTaskd(t)
				return td, storeTaskInfo(t, td, newQuickTaskCfg("s1"), TaskStatePending)
			},
			wantCancel:    true,
			wantExists:    true,
			wantStopState: TaskStateStopping,
		},
		{
			name: "running is canceled but stays until the goroutine exits",
			setup: func(t *testing.T) (*taskd, *taskInfo) {
				td := newTestTaskd(t)
				return td, storeTaskInfo(t, td, newQuickTaskCfg("s1"), TaskStateRunning)
			},
			wantCancel: true,
			wantExists: true,
		},
		{
			name: "already stopping",
			setup: func(t *testing.T) (*taskd, *taskInfo) {
				td := newTestTaskd(t)
				return td, storeTaskInfo(t, td, newQuickTaskCfg("s1"), TaskStateStopping)
			},
			wantErr:    ErrTaskAlreadyStopping,
			wantExists: true,
		},
		{
			name: "invalid state",
			setup: func(t *testing.T) (*taskd, *taskInfo) {
				td := newTestTaskd(t)
				return td, storeTaskInfo(t, td, newQuickTaskCfg("s1"), TaskState(99))
			},
			errText:    "task not running",
			wantExists: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td, ti := tt.setup(t)

			err := td.StopTask(context.Background(), "s1")

			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.errText != "":
				require.ErrorContains(t, err, tt.errText)
			default:
				require.NoError(t, err)
			}

			require.Equal(t, tt.wantExists, td.IsTaskExists("s1"))
			if tt.wantRemoved {
				require.False(t, td.IsTaskExists("s1"), "stopped task must leave the map")
			}
			if tt.wantCancel {
				require.ErrorIs(t, ti.ctx.Err(), context.Canceled, "stopped task ctx must be canceled")
			}
			if tt.wantStopState != TaskStateUnknown {
				require.Equal(t, tt.wantStopState, ti.getState())
			}
		})
	}
}

// ── queries ──

func TestTaskd_Query(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T) *taskd
		check func(t *testing.T, td *taskd)
	}{
		{
			name:  "missing task",
			setup: func(t *testing.T) *taskd { return newTestTaskd(t) },
			check: func(t *testing.T, td *taskd) {
				require.False(t, td.IsTaskExists("x"))

				state, err := td.GetTaskState("x")
				require.ErrorIs(t, err, ErrTaskNotExists)
				require.Equal(t, TaskStateUnknown, state)

				cfg, err := td.GetTaskCfg("x")
				require.ErrorIs(t, err, ErrTaskNotExists)
				require.Empty(t, cfg.ID)
			},
		},
		{
			name: "existing task",
			setup: func(t *testing.T) *taskd {
				td := newTestTaskd(t)
				storeTaskInfo(t, td, newQuickTaskCfg("q1"), TaskStateRunning)
				return td
			},
			check: func(t *testing.T, td *taskd) {
				require.True(t, td.IsTaskExists("q1"))

				state, err := td.GetTaskState("q1")
				require.NoError(t, err)
				require.Equal(t, TaskStateRunning, state)

				cfg, err := td.GetTaskCfg("q1")
				require.NoError(t, err)
				require.Equal(t, "q1", cfg.ID)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.check(t, tt.setup(t)) })
	}
}

func TestTaskd_List(t *testing.T) {
	tests := []struct {
		name  string
		build func(t *testing.T) *taskd
		check func(t *testing.T, td *taskd)
	}{
		{
			name:  "empty",
			build: func(t *testing.T) *taskd { return newTestTaskd(t) },
			check: func(t *testing.T, td *taskd) {
				require.Empty(t, td.ListTaskIDs())
				require.Empty(t, td.ListPendingTaskIDs())
				require.Empty(t, td.ListRunningTaskIDs())
				require.Empty(t, td.ListStoppingTaskIDs())
			},
		},
		{
			name: "grouped by state",
			build: func(t *testing.T) *taskd {
				td := newTestTaskd(t)
				storeTaskInfo(t, td, newQuickTaskCfg("p1"), TaskStatePending)
				storeTaskInfo(t, td, newQuickTaskCfg("r1"), TaskStateRunning)
				storeTaskInfo(t, td, newQuickTaskCfg("u1"), TaskStateUnknown)
				return td
			},
			check: func(t *testing.T, td *taskd) {
				all := td.ListTaskIDs()
				require.ElementsMatch(t, []string{"p1", "r1", "u1"}, all)
				require.Equal(t, []string{"p1"}, td.ListPendingTaskIDs())
				require.Equal(t, []string{"r1"}, td.ListRunningTaskIDs())
				require.Empty(t, td.ListStoppingTaskIDs())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.check(t, tt.build(t)) })
	}
}

// ── hooks ──

func TestTaskd_Hooks(t *testing.T) {
	tests := []struct {
		name    string
		cfg     task.Cfg
		wantErr bool
		attach  func(td *taskd, calls *hookCalls)
		want    func(t *testing.T, calls *hookCalls)
	}{
		{
			name: "all hooks fire in order",
			cfg:  newQuickTaskCfg("h1"),
			attach: func(td *taskd, calls *hookCalls) {
				td.OnTaskCreate(calls.record("create"))
				td.OnTaskRun(calls.record("run"))
				td.OnTaskDone(calls.record("done"))
			},
			want: func(t *testing.T, calls *hookCalls) {
				require.Equal(t, []string{"create", "run", "done"}, calls.snapshot())
			},
		},
		{
			name:    "done hook sees the task error",
			cfg:     panicTaskCfg("h2"),
			wantErr: true,
			attach: func(td *taskd, calls *hookCalls) {
				td.OnTaskDone(func(ctx context.Context, tk *task.Task, err error, extra *HookExtraData) {
					calls.record("done")(ctx, tk, err, extra)
					require.Error(t, err)
				})
			},
			want: func(t *testing.T, calls *hookCalls) {
				require.Equal(t, []string{"done"}, calls.snapshot())
			},
		},
		{
			name: "panicking hook is isolated",
			cfg:  newQuickTaskCfg("h3"),
			attach: func(td *taskd, calls *hookCalls) {
				td.OnTaskCreate(func(context.Context, *task.Task, error, *HookExtraData) {
					panic("hook boom")
				})
				td.OnTaskCreate(calls.record("create"))
			},
			want: func(t *testing.T, calls *hookCalls) {
				require.Equal(t, []string{"create"}, calls.snapshot())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := newTestTaskd(t)
			calls := &hookCalls{}
			tt.attach(td, calls)

			_, err := td.SubmitTaskAndWait(context.Background(), tt.cfg)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			tt.want(t, calls)
		})
	}
}

type hookCalls struct {
	mu   sync.Mutex
	seen []string
}

func (h *hookCalls) record(name string) Hook {
	return func(context.Context, *task.Task, error, *HookExtraData) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.seen = append(h.seen, name)
	}
}

func (h *hookCalls) snapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.seen...)
}

// ── submit(white-box) ──

func TestTaskd_Submit(t *testing.T) {
	tests := []struct {
		name    string
		wait    bool
		setup   func(t *testing.T, td *taskd) (*taskInfo, func(t *testing.T))
		wantErr error
		errText string
	}{
		{
			name: "state changed before submit",
			setup: func(t *testing.T, _ *taskd) (*taskInfo, func(t *testing.T)) {
				ti := newTaskInfo(t, newQuickTaskCfg("t1"))
				ti.state = TaskStateStopping
				return ti, nil
			},
			errText: "task state changed before submit",
		},
		{
			name: "taskd already stopping",
			setup: func(t *testing.T, td *taskd) (*taskInfo, func(t *testing.T)) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				td.ctx = ctx
				return newTaskInfo(t, newBlockTaskCfg("t1", make(chan struct{}))), nil
			},
			wantErr: ErrStopping,
		},
		{
			name: "pool stopped",
			wait: true,
			setup: func(t *testing.T, td *taskd) (*taskInfo, func(t *testing.T)) {
				require.NoError(t, td.pool.Stop().Wait())
				return newTaskInfo(t, newQuickTaskCfg("t1")), nil
			},
			wantErr: ErrStopping,
		},
		{
			name: "task panic is reported by wait",
			wait: true,
			setup: func(t *testing.T, _ *taskd) (*taskInfo, func(t *testing.T)) {
				return newTaskInfo(t, panicTaskCfg("t1")), nil
			},
			errText: "panic on running task",
		},
		{
			name: "wait sees the run error",
			wait: true,
			setup: func(t *testing.T, _ *taskd) (*taskInfo, func(t *testing.T)) {
				return newTaskInfo(t, panicTaskCfg("t1")), nil
			},
			errText: "run task failed",
		},
		{
			name: "run hook sees no error",
			wait: true,
			setup: func(t *testing.T, td *taskd) (*taskInfo, func(t *testing.T)) {
				var hookErr error
				td.OnTaskRun(func(_ context.Context, _ *task.Task, err error, _ *HookExtraData) {
					hookErr = err
				})
				return newTaskInfo(t, newQuickTaskCfg("t1")), func(t *testing.T) {
					require.NoError(t, hookErr)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := newTestTaskd(t)
			ti, post := tt.setup(t, td)

			_, err := td.submit(ti, tt.wait)

			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.errText != "":
				require.ErrorContains(t, err, tt.errText)
			default:
				require.NoError(t, err)
			}
			require.False(t, td.IsTaskExists(ti.task.Cfg().ID))
			if post != nil {
				post(t)
			}
		})
	}
}

// ── internals ──

func TestTaskd_RemoveTaskInfo(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T, td *taskd, ti *taskInfo)
	}{
		{
			name: "removes the matching instance",
			run: func(t *testing.T, td *taskd, ti *taskInfo) {
				td.removeTaskInfo("k", ti)
				require.False(t, td.IsTaskExists("k"))
			},
		},
		{
			name: "keeps a replaced instance",
			run: func(t *testing.T, td *taskd, ti *taskInfo) {
				other := newTaskInfo(t, newQuickTaskCfg("k"))
				td.taskInfoMap.Store("k", other)

				td.removeTaskInfo("k", ti) // stale ti must not delete the new one
				require.True(t, td.IsTaskExists("k"))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := newTestTaskd(t)
			ti := newTaskInfo(t, newQuickTaskCfg("k"))
			td.taskInfoMap.Store("k", ti)

			tt.run(t, td, ti)
		})
	}
}

func TestTaskd_GetTaskInfo(t *testing.T) {
	tests := []struct {
		name  string
		store bool
		want  bool
	}{
		{"missing", false, false},
		{"present", true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := newTestTaskd(t)
			if tt.store {
				storeTaskInfo(t, td, newQuickTaskCfg("g1"), TaskStatePending)
			}

			require.Equal(t, tt.want, td.getTaskInfo("g1") != nil)
		})
	}
}

func TestMergedCtx(t *testing.T) {
	tests := []struct {
		name   string
		run    func(t *testing.T)
		wantOK func(t *testing.T, ctx context.Context)
	}{
		{
			name: "caller cancel propagates",
			run: func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				cctx, stop := mergedCtx(ctx, context.Background())
				cancel()
				stop()
				require.ErrorIs(t, cctx.Err(), context.Canceled)
			},
		},
		{
			name: "shutdown cancel propagates",
			run: func(t *testing.T) {
				shutdown, stopShutdown := context.WithCancel(context.Background())
				cctx, stop := mergedCtx(context.Background(), shutdown)
				stopShutdown()
				defer stop()
				require.Eventually(t, func() bool { return cctx.Err() != nil }, time.Second, time.Millisecond)
			},
		},
		{
			name: "stop cancels and unregisters the watch",
			run: func(t *testing.T) {
				shutdown, stopShutdown := context.WithCancel(context.Background())
				defer stopShutdown()
				cctx, stop := mergedCtx(context.Background(), shutdown)

				stop()

				require.ErrorIs(t, cctx.Err(), context.Canceled)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.run(t) })
	}
}

func TestNewCfg(t *testing.T) {
	cfg := NewCfg()

	require.Equal(t, DefaultPoolSize, cfg.Size)
	require.Equal(t, DefaultQueueSize, cfg.QueueSize)
	require.Equal(t, DefaultShutdownTimeout, cfg.ShutdownTimeout)
}

// TestTaskd_Submit_StateChangedBeforeRun drives the Pending→Running transition
// failure: the task is stopped while still queued, then the worker picks it up.
func TestTaskd_Submit_StateChangedBeforeRun(t *testing.T) {
	td := newTestTaskd(t)
	td.pool = pond.NewPool(1, pond.WithQueueSize(td.cfg.QueueSize))

	blocker := make(chan struct{})
	td.pool.Submit(func() { <-blocker }) // occupy the only worker

	block := make(chan struct{})
	defer close(block)
	_, err := td.SubmitTask(context.Background(), newBlockTaskCfg("t1", block))
	require.NoError(t, err)
	require.Equal(t, TaskStatePending, td.getTaskInfo("t1").getState())

	require.NoError(t, td.StopTask(context.Background(), "t1")) // Pending→Stopping, entry dropped

	close(blocker) // worker now runs f(): changeState(Pending→Running) fails
	require.Eventually(t, func() bool { return !td.IsTaskExists("t1") }, 2*time.Second, 5*time.Millisecond)
}

// TestTaskd_Submit_StoppingFromCreateHook cancels taskd from inside a create
// hook. The hook runs after createAndSubmit's second shutdown check, so the
// cancellation is observed by submit's own check.
func TestTaskd_Submit_StoppingFromCreateHook(t *testing.T) {
	td := newTestTaskd(t)
	tdCtx, stopTd := context.WithCancel(context.Background())
	defer stopTd()
	td.ctx = tdCtx
	td.OnTaskCreate(func(context.Context, *task.Task, error, *HookExtraData) {
		stopTd()
	})

	_, err := td.SubmitTask(context.Background(), newQuickTaskCfg("c1"))

	require.ErrorIs(t, err, ErrStopping)
	require.False(t, td.IsTaskExists("c1"))
}

// rejectPool returns an already-completed failing task, so submit observes the
// completion inline (the real pool always hands off asynchronously).
type rejectPool struct {
	pond.Pool
	err error
}

func (p *rejectPool) SubmitErr(func() error) pond.Task { return doneTask{err: p.err} }

type doneTask struct{ err error }

func (d doneTask) Done() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

func (d doneTask) Wait() error { return d.err }

func TestTaskd_Submit_RejectedInline(t *testing.T) {
	tests := []struct {
		name    string
		poolErr error
		wantErr error
		errText string
	}{
		{"pool stopped", pond.ErrPoolStopped, ErrStopping, ""},
		{"other pool error", errors.New("boom"), nil, "run task failed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			td := newTestTaskd(t)
			td.pool = &rejectPool{err: tt.poolErr}
			ti := newTaskInfo(t, newQuickTaskCfg("t1"))

			_, err := td.submit(ti, false)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.ErrorContains(t, err, tt.errText)
			}
			require.False(t, td.IsTaskExists("t1"))
		})
	}
}
