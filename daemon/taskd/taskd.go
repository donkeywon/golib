package taskd

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alitto/pond/v2"
	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/plugin"
	"github.com/donkeywon/golib/task"
	"github.com/donkeywon/golib/util/reflects"
	"github.com/donkeywon/golib/util/v"
	"github.com/rs/zerolog"
)

const DaemonTypeTaskd boot.DaemonType = "taskd"

var (
	ErrNotReady                      = errors.New("not ready")
	ErrStopping                      = errors.New("stopping, reject")
	ErrTaskNotExists                 = errors.New("task not exists")
	ErrTaskAlreadyExists             = errors.New("task already exists")
	ErrTaskAlreadyStopping           = errors.New("task already stopping")
	ErrTaskStateChangedBeforeRunning = errors.New("task state changed before running")
)

type TaskState uint32

func (ts TaskState) String() string {
	var s string
	switch ts {
	case TaskStatePending:
		s = "pending"
	case TaskStateRunning:
		s = "running"
	case TaskStateStopping:
		s = "stopping"
	case TaskStateUnknown:
		s = "unknown"
	default:
		s = "unknown"
	}
	return s
}

const (
	TaskStateUnknown  TaskState = 0
	TaskStatePending  TaskState = 1
	TaskStateRunning  TaskState = 2
	TaskStateStopping TaskState = 3
)

type Hook func(context.Context, *task.Task, error, *HookExtraData)

type HookExtraData struct {
	Wait bool
}

type taskInfo struct {
	task   *task.Task
	mu     sync.RWMutex
	state  TaskState
	ctx    context.Context
	cancel context.CancelFunc
}

func (ti *taskInfo) changeState(from, to TaskState) (TaskState, bool) {
	ti.mu.Lock()
	defer ti.mu.Unlock()

	if ti.state != from {
		return ti.state, false
	}

	ti.state = to
	return from, true
}

func (ti *taskInfo) getState() TaskState {
	ti.mu.RLock()
	defer ti.mu.RUnlock()

	return ti.state
}

type Taskd interface {
	boot.Daemon
	SubmitTask(ctx context.Context, taskCfg task.Cfg) (*task.Task, error)
	SubmitTaskAndWait(ctx context.Context, taskCfg task.Cfg) (*task.Task, error)
	StopTask(ctx context.Context, taskID string) error

	IsTaskExists(taskID string) bool
	ListTaskIDs() []string
	ListPendingTaskIDs() []string
	ListRunningTaskIDs() []string
	ListStoppingTaskIDs() []string
	GetTaskState(taskID string) (TaskState, error)
	GetTaskCfg(taskID string) (task.Cfg, error)
	OnTaskCreate(hooks ...Hook)
	OnTaskRun(hooks ...Hook)
	OnTaskDone(hooks ...Hook)
}

var _ Taskd = (*taskd)(nil)

type taskd struct {
	cfg Cfg
	l   *zerolog.Logger
	ctx context.Context

	ready atomic.Bool

	pool pond.Pool

	taskInfoMap sync.Map

	createHooks []Hook
	runHooks    []Hook
	doneHooks   []Hook
}

func New() boot.Daemon {
	return &taskd{}
}

func (td *taskd) Init(ctx context.Context) error {
	err := v.StructCtx(ctx, &td.cfg)
	if err != nil {
		return err
	}
	return nil
}

func (td *taskd) Run(ctx context.Context) error {
	td.pool = pond.NewPool(td.cfg.Size, pond.WithQueueSize(td.cfg.QueueSize), pond.WithContext(ctx))

	td.l = zerolog.Ctx(ctx)
	td.ctx = ctx
	td.ready.Store(true)

	<-ctx.Done()
	select {
	case <-td.pool.Stop().Done():
	case <-time.After(td.cfg.ShutdownTimeout):
	}
	return ctx.Err()
}

func (td *taskd) SetCfg(cfg Cfg) {
	td.cfg = cfg
}

func (td *taskd) SubmitTask(ctx context.Context, taskCfg task.Cfg) (*task.Task, error) {
	return td.createAndSubmit(ctx, taskCfg, false)
}

func (td *taskd) SubmitTaskAndWait(ctx context.Context, taskCfg task.Cfg) (*task.Task, error) {
	return td.createAndSubmit(ctx, taskCfg, true)
}

func (td *taskd) StopTask(ctx context.Context, taskID string) error {
	if !td.ready.Load() {
		return ErrNotReady
	}

	select {
	case <-td.ctx.Done():
		return ErrStopping
	default:
	}

	ti := td.getTaskInfo(taskID)
	if ti == nil {
		return ErrTaskNotExists
	}

	_, success := ti.changeState(TaskStateUnknown, TaskStateStopping)
	if success {
		td.removeTaskInfo(taskID, ti)
		ti.cancel()
		return nil
	}

	_, success = ti.changeState(TaskStatePending, TaskStateStopping)
	if success {
		// clean by defer in submit
		ti.cancel()
		return nil
	}

	old, success := ti.changeState(TaskStateRunning, TaskStateStopping)
	if !success {
		if old == TaskStateStopping {
			return ErrTaskAlreadyStopping
		}
		return errs.Errorf("task not running: %s", old.String())
	}

	ti.cancel()
	return nil
}

func (td *taskd) IsTaskExists(taskID string) bool {
	ti := td.getTaskInfo(taskID)
	return ti != nil
}

func (td *taskd) GetTaskState(taskID string) (TaskState, error) {
	ti := td.getTaskInfo(taskID)
	if ti == nil {
		return TaskStateUnknown, ErrTaskNotExists
	}
	return ti.getState(), nil
}

func (td *taskd) GetTaskCfg(taskID string) (task.Cfg, error) {
	ti := td.getTaskInfo(taskID)
	if ti == nil {
		return task.Cfg{}, ErrTaskNotExists
	}
	return ti.task.Cfg(), nil
}

func (td *taskd) ListTaskIDs() []string {
	ids := make([]string, 0, 16)
	td.taskInfoMap.Range(func(id, _ any) bool {
		ids = append(ids, id.(string))
		return true
	})
	return ids
}

func (td *taskd) ListPendingTaskIDs() []string {
	return td.listIDsByState(TaskStatePending)
}

func (td *taskd) ListRunningTaskIDs() []string {
	return td.listIDsByState(TaskStateRunning)
}

func (td *taskd) ListStoppingTaskIDs() []string {
	return td.listIDsByState(TaskStateStopping)
}

func (td *taskd) OnTaskCreate(hooks ...Hook) {
	td.createHooks = append(td.createHooks, hooks...)
}

func (td *taskd) OnTaskRun(hooks ...Hook) {
	td.runHooks = append(td.runHooks, hooks...)
}

func (td *taskd) OnTaskDone(hooks ...Hook) {
	td.doneHooks = append(td.doneHooks, hooks...)
}

func (td *taskd) submit(ti *taskInfo, wait bool) (ran bool, err error) {
	id := ti.task.Cfg().ID
	var entered atomic.Bool
	defer func() {
		if err != nil && !entered.Load() {
			ti.cancel()
			td.removeTaskInfo(id, ti)
		}
	}()

	f := func() (err error) {
		entered.Store(true)
		defer ti.cancel()
		defer td.removeTaskInfo(id, ti)
		defer func() {
			if p := recover(); p != nil {
				err = errs.PanicToErrWithMsg(p, "panic on running task")
			}
			td.hookTask(context.WithoutCancel(td.ctx), ti.task, err, td.doneHooks, "done", &HookExtraData{Wait: wait})
		}()

		oldState, success := ti.changeState(TaskStatePending, TaskStateRunning)
		if !success {
			td.l.Info().Str("task_id", id).Str("task_state", oldState.String()).Msg("task state changed before running")
			return errs.Wrapf(ErrTaskStateChangedBeforeRunning, "current state: %s", oldState.String())
		}

		td.hookTask(ti.ctx, ti.task, nil, td.runHooks, "run", &HookExtraData{Wait: wait})
		return ti.task.Run(ti.ctx)
	}

	select {
	case <-td.ctx.Done():
		return false, ErrStopping
	default:
	}

	old, success := ti.changeState(TaskStateUnknown, TaskStatePending)
	if !success {
		return false, errs.Errorf("task state changed before submit: %s", old.String())
	}

	pt := td.pool.SubmitErr(f)
	if !wait {
		select {
		case <-pt.Done():
			if !entered.Load() {
				if err := pt.Wait(); err != nil {
					if errors.Is(err, pond.ErrPoolStopped) || td.ctx.Err() != nil {
						return false, ErrStopping
					}
					return false, errs.Wrapf(err, "run task failed: %s", id)
				}
			}
		default:
		}
		return entered.Load(), nil
	}

	if err := pt.Wait(); err != nil {
		if !entered.Load() && (errors.Is(err, pond.ErrPoolStopped) || td.ctx.Err() != nil) {
			return false, ErrStopping
		}
		return entered.Load(), errs.Wrapf(err, "run task failed: %s", id)
	}
	return true, nil
}

func (td *taskd) createAndSubmit(ctx context.Context, taskCfg task.Cfg, wait bool) (*task.Task, error) {
	if !td.ready.Load() {
		return nil, ErrNotReady
	}

	select {
	case <-td.ctx.Done():
		return nil, ErrStopping
	default:
	}

	err := v.Struct(&taskCfg)
	if err != nil {
		return nil, errs.Wrap(err, "invalid task cfg")
	}

	hookExtra := &HookExtraData{Wait: wait}

	t, err := td.createTask(taskCfg)
	if err != nil {
		td.hookTask(ctx, t, err, td.createHooks, "create", hookExtra)
		return t, errs.Wrapf(err, "create task failed")
	}

	select {
	case <-td.ctx.Done():
		return nil, ErrStopping
	default:
	}

	ti := &taskInfo{task: t}
	if wait {
		ti.ctx, ti.cancel = mergedCtx(ctx, td.ctx)
	} else {
		ti.ctx, ti.cancel = context.WithCancel(td.ctx)
	}
	if _, loaded := td.taskInfoMap.LoadOrStore(taskCfg.ID, ti); loaded {
		ti.cancel()
		return nil, ErrTaskAlreadyExists
	}

	td.hookTask(ctx, t, nil, td.createHooks, "create", hookExtra)

	ran, err := td.submit(ti, wait)
	if err != nil {
		if ran {
			return t, err
		}
		return nil, errs.Wrap(err, "submit failed")
	}
	return t, nil
}

func mergedCtx(ctx, shutdown context.Context) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(shutdown, cancel)
	return cctx, func() {
		stop()
		cancel()
	}
}

func (td *taskd) createTask(cfg task.Cfg) (t *task.Task, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = errs.PanicToErrWithMsg(p, "panic on create task")
		}
	}()
	return plugin.CreateWithCfg[*task.Task](task.PluginTypeTask, cfg), nil
}

func (td *taskd) removeTaskInfo(taskID string, ti *taskInfo) {
	td.taskInfoMap.CompareAndDelete(taskID, ti)
}

func (td *taskd) getTaskInfo(taskID string) *taskInfo {
	tia, exists := td.taskInfoMap.Load(taskID)
	if !exists {
		return nil
	}
	return tia.(*taskInfo)
}

func (td *taskd) listIDsByState(state TaskState) []string {
	taskIDs := make([]string, 0, 16)
	td.taskInfoMap.Range(func(id, tia any) bool {
		ti := tia.(*taskInfo)
		if ti.getState() == state {
			taskIDs = append(taskIDs, ti.task.Cfg().ID)
		}
		return true
	})
	return taskIDs
}

func (td *taskd) hookTask(ctx context.Context, t *task.Task, err error, hooks []Hook, hookType string, extra *HookExtraData) {
	for i, h := range hooks {
		td.hook(ctx, t, err, h, i, hookType, extra)
	}
}

func (td *taskd) hook(ctx context.Context, t *task.Task, err error, h Hook, hookIdx int, hookType string, extra *HookExtraData) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}

		var taskID string
		if t != nil {
			taskID = t.Cfg().ID
		}
		td.l.Error().Err(errs.PanicToErr(p)).Str("task_id", taskID).Int("idx", hookIdx).Str("hook", reflects.GetFuncName(h)).Str("hook_type", hookType).Msg("panic on hook task")
	}()
	h(ctx, t, err, extra)
}
