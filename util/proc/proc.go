package proc

import (
	"context"
	"errors"
	"math"
	"os"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/donkeywon/golib/errs"
	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sync/errgroup"
)

var (
	MustKillSignals   = []syscall.Signal{syscall.SIGINT, syscall.SIGKILL}
	ErrProcessNotExit = errors.New("process not exit")
)

func isProcNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, process.ErrorProcessNotRunning)
}

func Exists(pid int) (bool, error) {
	return process.PidExists(int32(pid))
}

func WaitProcExit(ctx context.Context, pid int, interval time.Duration, count int) error {
	return waitExit(ctx, interval, count, func() (bool, error) { return Exists(pid) })
}

func WaitGroupExit(ctx context.Context, pgid int, interval time.Duration, count int) error {
	return waitExit(ctx, interval, count, func() (bool, error) { return GroupExists(pgid) })
}

func waitExit(ctx context.Context, interval time.Duration, count int, exists func() (bool, error)) error {
	if interval <= 0 {
		return errs.Errorf("invalid wait interval: %s", interval)
	}

	ok, err := exists()
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	inf := count == 0
	for {
		select {
		case <-ticker.C:
			ok, err = exists()
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}

		if !inf {
			count--
			if count <= 0 {
				return ErrProcessNotExit
			}
		}
	}
}

func GetSelfProcTree(ctx context.Context) ([]*process.Process, error) {
	all := make([]*process.Process, 0, 4)

	self, err := process.NewProcessWithContext(ctx, int32(os.Getpid()))
	if err != nil {
		return nil, err
	}
	all = append(all, self)

	allChildren, err := FindAllChildrenProcess(ctx, self)
	if err != nil {
		return nil, err
	}

	all = append(all, allChildren...)
	return all, nil
}

func CalcSelfCPUPercent(ctx context.Context, interval time.Duration) (float64, error) {
	return CalcProcCPUPercent(ctx, os.Getpid(), interval)
}

func CalcSelfProcTreeCPUPercent(ctx context.Context, interval time.Duration) (float64, error) {
	return CalcProcTreeCPUPercent(ctx, os.Getpid(), interval)
}

func CalcSelfMemoryUsage(ctx context.Context) (uint64, error) {
	return CalcProcMemoryUsage(ctx, os.Getpid())
}

func CalcSelfProcTreeMemoryUsage(ctx context.Context) (uint64, error) {
	return CalcProcTreeMemoryUsage(ctx, os.Getpid())
}

func CalcProcCPUPercent(ctx context.Context, pid int, interval time.Duration) (float64, error) {
	ps, err := pidsToProcess(ctx, true, pid)
	if err != nil {
		return 0, err
	}

	return CalcProcessesCPUPercent(ctx, interval, ps...)
}

func CalcProcTreeCPUPercent(ctx context.Context, pid int, interval time.Duration) (float64, error) {
	procTree, err := pidToProcessTree(ctx, true, pid)
	if err != nil {
		return 0, err
	}

	return CalcProcessesCPUPercent(ctx, interval, procTree...)
}

func CalcProcMemoryUsage(ctx context.Context, pid int) (uint64, error) {
	ps, err := pidsToProcess(ctx, true, pid)
	if err != nil {
		return 0, err
	}

	return CalcProcessesMemoryUsage(ps...)
}

func CalcProcTreeMemoryUsage(ctx context.Context, pid int) (uint64, error) {
	procTree, err := pidToProcessTree(ctx, true, pid)
	if err != nil {
		return 0, err
	}

	return CalcProcessesMemoryUsage(procTree...)
}

func CalcProcessesCPUPercent(ctx context.Context, interval time.Duration, ps ...*process.Process) (float64, error) {
	var totalCPU float64

	eg, ctx := errgroup.WithContext(ctx)
	for _, p := range ps {
		eg.Go(func() error {
			cpuPercent, err := p.PercentWithContext(ctx, interval)
			if isProcNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}

			atomicAddFloat64(&totalCPU, cpuPercent)
			return nil
		})
	}

	err := eg.Wait()
	if err != nil {
		return 0, err
	}

	return totalCPU, nil
}

func CalcProcessesMemoryUsage(ps ...*process.Process) (uint64, error) {
	var totalMemory uint64
	for _, p := range ps {
		memInfo, err := p.MemoryInfo()
		if isProcNotExist(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		totalMemory += memInfo.RSS
	}
	return totalMemory, nil
}

func atomicAddFloat64(addr *float64, delta float64) (newVal float64) {
	addrUint64 := (*uint64)(unsafe.Pointer(addr))
	for {
		oldBits := atomic.LoadUint64(addrUint64)
		oldVal := math.Float64frombits(oldBits)
		newVal = oldVal + delta
		newBits := math.Float64bits(newVal)
		if atomic.CompareAndSwapUint64(addrUint64, oldBits, newBits) {
			return newVal
		}
	}
}

func pidsToProcess(ctx context.Context, skipNotExists bool, pids ...int) ([]*process.Process, error) {
	if len(pids) == 0 {
		return nil, nil
	}

	ps := make([]*process.Process, 0, len(pids))
	for _, pid := range pids {
		p, err := process.NewProcessWithContext(ctx, int32(pid))
		if err != nil {
			if skipNotExists && isProcNotExist(err) {
				continue
			}
			return nil, err
		}
		ps = append(ps, p)
	}
	return ps, nil
}

func pidToProcessTree(ctx context.Context, skipNotExists bool, pid int) ([]*process.Process, error) {
	children, err := FindAllChildrenPid(ctx, pid)
	if err != nil {
		return nil, err
	}

	all := make([]int, 0, 1+len(children))
	all = append(all, pid)
	all = append(all, children...)

	procTree, err := pidsToProcess(ctx, skipNotExists, all...)
	if err != nil {
		return nil, err
	}

	return procTree, nil
}
