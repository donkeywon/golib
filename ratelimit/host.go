package ratelimit

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/plugin"
	"github.com/donkeywon/golib/util/eth"
	"github.com/donkeywon/golib/util/v"
	"github.com/rs/zerolog"
	"github.com/shirou/gopsutil/v4/net"
	"golang.org/x/time/rate"
)

func init() {
	plugin.Reg(TypeHost, func() RxTxRateLimiter { return NewHost() }, NewHostCfg)
}

const (
	TypeHost Type = "host"

	bytesPerMB = 1 << 20
	bitsPerMb  = 1_000_000
)

type HostCfg struct {
	Nic             string `json:"nic"              yaml:"nic"             validate:"required"`
	MonitorInterval int    `json:"monitor_interval" yaml:"monitorInterval" validate:"gt=0"`
	MaxPercent      int    `json:"max_percent"      yaml:"maxPercent"      validate:"gt=0,lte=100"`
	MaxMBps         int    `json:"max_mbps"         yaml:"maxMBps"         validate:"gt=0"`
	MinMBps         int    `json:"min_mbps"         yaml:"minMBps"         validate:"gt=0,ltefield=MaxMBps"`
}

func NewHostCfg() HostCfg {
	return HostCfg{}
}

type Host struct {
	cfg HostCfg

	nicSpeedMBps  int
	nicSpeedMBpsF float64
	maxMBps       float64
	minMBps       float64
	minBurst      int

	rxRL *rate.Limiter
	txRL *rate.Limiter

	selfRxPass     atomic.Uint64
	selfTxPass     atomic.Uint64
	selfLastRxPass uint64
	selfLastTxPass uint64

	hasLastNicStats bool
	lastNicRxBytes  uint64
	lastNicTxBytes  uint64
	lastSampleTime  time.Time

	l *zerolog.Logger

	mu            sync.Mutex
	closed        bool
	monitorCancel context.CancelFunc
	wg            sync.WaitGroup
}

func NewHost() *Host {
	return &Host{}
}

func (h *Host) SetCfg(cfg HostCfg) {
	h.cfg = cfg
}

func (h *Host) Init(ctx context.Context) error {
	err := v.Struct(h.cfg)
	if err != nil {
		return err
	}

	h.l = zerolog.Ctx(ctx)

	h.l.Info().Str("nic", h.cfg.Nic).Msg("use nic")
	nicSpeedMbps, err := eth.GetNicSpeed(ctx, h.cfg.Nic)
	if err != nil {
		return errs.Wrapf(err, "get nic speed failed: %s", h.cfg.Nic)
	}

	if nicSpeedMbps <= 0 {
		return errs.Errorf("nic speed must gt 0")
	}

	h.nicSpeedMBpsF = float64(nicSpeedMbps) * bitsPerMb / 8.0 / bytesPerMB
	h.nicSpeedMBps = int(h.nicSpeedMBpsF)
	h.maxMBps = min(h.nicSpeedMBpsF*float64(h.cfg.MaxPercent)/100.0, float64(h.cfg.MaxMBps))
	maxBurst := int(h.maxMBps * bytesPerMB)
	if h.maxMBps <= 0 || maxBurst <= 0 {
		return errs.Errorf("max rate limit must gt 0")
	}
	h.minMBps = min(float64(h.cfg.MinMBps), h.maxMBps)
	h.minBurst = max(int(h.minMBps*bytesPerMB), 1)

	h.rxRL = rate.NewLimiter(rate.Limit(h.maxMBps*bytesPerMB), maxBurst)
	h.txRL = rate.NewLimiter(rate.Limit(h.maxMBps*bytesPerMB), maxBurst)

	h.l.Info().
		Str("nic_speed", f2MBps(h.nicSpeedMBpsF)).
		Str("max", f2MBps(h.maxMBps)).
		Str("min", f2MBps(h.minMBps)).
		Msg("nic rate limit info")

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errs.New("host rate limiter already closed")
	}
	monitorCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	h.monitorCancel = cancel
	h.wg.Go(func() { h.monitor(monitorCtx) })
	h.mu.Unlock()

	return nil
}

func (h *Host) Close() error {
	h.mu.Lock()
	h.closed = true
	cancel := h.monitorCancel
	h.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	h.wg.Wait()
	return nil
}

func (h *Host) NicSpeedMBps() int {
	return h.nicSpeedMBps
}

func (h *Host) RxWaitN(ctx context.Context, n int, timeout time.Duration) error {
	return h.waitN(ctx, h.rxRL, &h.selfRxPass, n, timeout)
}

func (h *Host) TxWaitN(ctx context.Context, n int, timeout time.Duration) error {
	return h.waitN(ctx, h.txRL, &h.selfTxPass, n, timeout)
}

func (h *Host) waitN(ctx context.Context, rl *rate.Limiter, pass *atomic.Uint64, n int, timeout time.Duration) error {
	if ctx == nil {
		panic("nil context")
	}
	if n < 0 {
		return errs.Errorf("rate limit wait n must ge 0: %d", n)
	}
	if n == 0 {
		return nil
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for remain := n; remain > 0; {
		chunk := min(remain, h.minBurst)
		if err := rl.WaitN(ctx, chunk); err != nil {
			return err
		}
		remain -= chunk
	}
	pass.Add(uint64(n))
	return nil
}

func (h *Host) monitor(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	h.sampleBaseline(ctx)

	interval := time.Duration(h.cfg.MonitorInterval) * time.Second
	t := time.NewTicker(interval)
	defer t.Stop()

	nic := h.cfg.Nic
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			stats, err := net.IOCountersWithContext(ctx, true)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				h.setRxTxLimit(h.minMBps, h.minMBps)
				h.l.Error().Err(err).Str("min_limit", f2MBps(h.minMBps)).Msg("get nic stats fail, use min limit")
				continue
			}

			stat := findNicStat(stats, nic)
			if stat == nil {
				h.setRxTxLimit(h.minMBps, h.minMBps)
				h.l.Error().Str("nic", nic).Str("min_limit", f2MBps(h.minMBps)).Any("stats", stats).Msg("nic stats not found, use min limit")
				continue
			}

			h.handleNetDevStats(stat)
		}
	}
}

func (h *Host) sampleBaseline(ctx context.Context) {
	stats, err := net.IOCountersWithContext(ctx, true)
	if err != nil {
		return
	}
	stat := findNicStat(stats, h.cfg.Nic)
	if stat == nil {
		return
	}
	h.selfLastRxPass = h.selfRxPass.Load()
	h.selfLastTxPass = h.selfTxPass.Load()
	h.lastNicRxBytes = stat.BytesRecv
	h.lastNicTxBytes = stat.BytesSent
	h.lastSampleTime = time.Now()
	h.hasLastNicStats = true
}

func findNicStat(stats []net.IOCountersStat, nic string) *net.IOCountersStat {
	for i := range stats {
		if stats[i].Name == nic {
			return &stats[i]
		}
	}
	return nil
}

func (h *Host) setRxTxLimit(rxL float64, txL float64) {
	h.rxRL.SetLimit(rate.Limit(rxL * bytesPerMB))
	h.rxRL.SetBurst(max(int(rxL*bytesPerMB), h.minBurst))
	h.txRL.SetLimit(rate.Limit(txL * bytesPerMB))
	h.txRL.SetBurst(max(int(txL*bytesPerMB), h.minBurst))
}

func (h *Host) handleNetDevStats(stat *net.IOCountersStat) {
	now := time.Now()
	curNicRxBytes := stat.BytesRecv
	curNicTxBytes := stat.BytesSent
	rxPass := h.selfRxPass.Load()
	txPass := h.selfTxPass.Load()

	if !h.hasLastNicStats {
		h.setRxTxLimit(h.minMBps, h.minMBps)
		h.l.Debug().Uint64("cur_nic_rx_bytes", curNicRxBytes).Uint64("cur_nic_tx_bytes", curNicTxBytes).Str("min", f2MBps(h.minMBps)).Msg("first nic stats sample, use min limit")
		h.lastNicRxBytes = curNicRxBytes
		h.lastNicTxBytes = curNicTxBytes
		h.selfLastRxPass = rxPass
		h.selfLastTxPass = txPass
		h.lastSampleTime = now
		h.hasLastNicStats = true
		return
	}

	elapsed := now.Sub(h.lastSampleTime).Seconds()
	if elapsed <= 0 {
		return
	}

	var (
		rxSub uint64
		txSub uint64
	)
	if curNicRxBytes < h.lastNicRxBytes {
		h.l.Warn().Uint64("last_nic_rx_bytes", h.lastNicRxBytes).Uint64("cur_nic_rx_bytes", curNicRxBytes).Msg("cur rx bytes is small than last rx bytes")
	} else {
		rxSub = curNicRxBytes - h.lastNicRxBytes
	}
	if curNicTxBytes < h.lastNicTxBytes {
		h.l.Warn().Uint64("last_nic_tx_bytes", h.lastNicTxBytes).Uint64("cur_nic_tx_bytes", curNicTxBytes).Msg("cur tx bytes is small than last tx bytes")
	} else {
		txSub = curNicTxBytes - h.lastNicTxBytes
	}

	selfRxSpeedMBps := float64(rxPass-h.selfLastRxPass) / bytesPerMB / elapsed
	selfTxSpeedMBps := float64(txPass-h.selfLastTxPass) / bytesPerMB / elapsed
	rxMBps := float64(rxSub) / bytesPerMB / elapsed
	txMBps := float64(txSub) / bytesPerMB / elapsed
	rxLimit := calcLimit(rxMBps, h.maxMBps, h.minMBps, h.nicSpeedMBpsF, selfRxSpeedMBps)
	txLimit := calcLimit(txMBps, h.maxMBps, h.minMBps, h.nicSpeedMBpsF, selfTxSpeedMBps)
	h.l.Info().
		Str("nic_speed", f2MBps(h.nicSpeedMBpsF)).
		Str("rx_speed", f2MBps(rxMBps)).
		Str("tx_speed", f2MBps(txMBps)).
		Str("rx_limit", f2MBps(rxLimit)).
		Str("tx_limit", f2MBps(txLimit)).
		Str("max", f2MBps(h.maxMBps)).
		Str("min", f2MBps(h.minMBps)).
		Uint64("nic_rx_bytes", curNicRxBytes).
		Uint64("nic_tx_bytes", curNicTxBytes).
		Msg("nic limit")
	h.setRxTxLimit(rxLimit, txLimit)

	h.lastNicRxBytes = curNicRxBytes
	h.lastNicTxBytes = curNicTxBytes
	h.selfLastRxPass = rxPass
	h.selfLastTxPass = txPass
	h.lastSampleTime = now
}

func f2MBps(f float64) string {
	return fmt.Sprintf("%.3f MB/s", f)
}

func calcLimit(cur, maxLimit, minLimit, nic, self float64) float64 {
	usable := nic * 0.95
	others := max(cur-self, 0)
	avail := usable - others
	if avail <= minLimit {
		return minLimit
	}
	if avail >= maxLimit {
		return maxLimit
	}
	return avail
}
