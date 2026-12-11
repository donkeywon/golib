package raftd

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DeRuina/timberjack"
	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/v"
	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"github.com/rs/zerolog"
)

var (
	ErrDuplicateNode = errors.New("duplicate node id or addr")
	ErrNodeNotExists = errors.New("node not exists")
	ErrNotReady      = errors.New("not ready")
)

var _ Raftd = (*raftd)(nil)

type Raftd interface {
	boot.Daemon
	Raft() *raft.Raft
	SetFSM(raft.FSM)
	FSM() raft.FSM
	HasLeader() bool
	Self() string
	Nodes() ([]raft.Server, []string, []string, error)
	AddNode(node Node, timeout time.Duration) error
	DelNode(node Node, timeout time.Duration) error
	Node(id string) (raft.Server, error)
	TransferLeadershipTo(node Node) error
	ApplyLog(p []byte) (any, error)
	Snapshot() error
	OnFailedHeartbeat(f func(context.Context, string, time.Time))
	OnResumedHeartbeat(f func(context.Context, string))
	OnNodeRemoved(f func(context.Context, string, string))
	OnNodeAdded(f func(context.Context, string, string))
}

const DaemonTypeRaftd boot.DaemonType = "raftd"

type raftd struct {
	cfg Cfg

	l *zerolog.Logger

	r    *raft.Raft
	ob   *raft.Observer
	obCh chan raft.Observation

	onFailedHeartbeat  []func(context.Context, string, time.Time)
	onResumedHeartbeat []func(context.Context, string)
	onNodeRemoved      []func(context.Context, string, string)
	onNodeAdded        []func(context.Context, string, string)

	closers []io.Closer

	fsm raft.FSM
}

func New() boot.Daemon {
	return &raftd{
		obCh: make(chan raft.Observation, 1024),
	}
}

type initializer interface {
	Init(context.Context) error
}

func (r *raftd) Init(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			if closeErr := r.close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
			r.r = nil
		}
	}()

	err = v.StructCtx(ctx, &r.cfg)
	if err != nil {
		return errs.Wrap(err, "invalid config")
	}
	var selfFound bool
	for _, node := range r.cfg.Nodes {
		if r.cfg.NodeID == node.ID {
			selfFound = true
			break
		}
	}
	if !selfFound {
		return errs.Errorf("self node not found in config nodes: %v", r.cfg.Nodes)
	}

	r.l = zerolog.Ctx(ctx)

	if r.fsm == nil {
		panic("nil raft fsm")
	}

	if i, ok := r.fsm.(initializer); ok {
		err = i.Init(ctx)
		if err != nil {
			return errs.Wrap(err, "failed to init raft fsm")
		}
	}

	logger, logCloser := r.buildLogger()
	if logCloser != nil {
		r.closers = append(r.closers, logCloser)
	}

	var raftClosers []io.Closer
	r.r, raftClosers, err = newRaft(&r.cfg, r.fsm, logger)
	if err != nil {
		return errs.Wrap(err, "failed to init raft node")
	}
	r.closers = append(r.closers, raftClosers...)

	r.l.Info().Uint64("last", r.r.LastIndex()).Uint64("applied", r.r.AppliedIndex()).Uint64("commit", r.r.CommitIndex()).Msg("raft log index")

	if r.cfg.NodeID == r.cfg.Nodes[0].ID {
		raftBootstrapCfg := raft.Configuration{
			Servers: make([]raft.Server, len(r.cfg.Nodes)),
		}

		for i := range r.cfg.Nodes {
			raftBootstrapCfg.Servers[i] = raft.Server{
				ID:      raft.ServerID(r.cfg.Nodes[i].ID),
				Address: raft.ServerAddress(r.cfg.Nodes[i].Addr()),
			}
		}

		future := r.r.BootstrapCluster(raftBootstrapCfg)
		err = future.Error()
		if err != nil {
			if errors.Is(err, raft.ErrCantBootstrap) {
				r.l.Info().Msg("already bootstrap")
			} else {
				return errs.Wrap(err, "failed to bootstrap raft cluster")
			}
		}
	}

	return r.waitLeader(ctx)
}

func (r *raftd) Run(ctx context.Context) error {
	r.ob = raft.NewObserver(r.obCh, false, nil)
	r.r.RegisterObserver(r.ob)

	wg := sync.WaitGroup{}
	wg.Go(func() {
		r.observe(ctx)
	})

	<-ctx.Done()

	r.r.DeregisterObserver(r.ob)
	allErr := []error{ctx.Err()}
	if err := r.shutdown(); err != nil {
		allErr = append(allErr, err)
	}
	wg.Wait()
	if err := r.closeClosers(); err != nil {
		allErr = append(allErr, err)
	}
	return errors.Join(allErr...)
}

func (r *raftd) shutdown() error {
	if r.r == nil {
		return nil
	}
	if err := r.r.Shutdown().Error(); err != nil {
		return errs.Wrap(err, "shutdown raft failed")
	}
	return nil
}

func (r *raftd) closeClosers() error {
	if len(r.closers) == 0 {
		return nil
	}
	allErr := make([]error, 0, len(r.closers))
	for _, c := range slices.Backward(r.closers) {
		if err := c.Close(); err != nil {
			allErr = append(allErr, err)
		}
	}
	r.closers = nil
	return errors.Join(allErr...)
}

func (r *raftd) close() error {
	return errors.Join(r.shutdown(), r.closeClosers())
}

func (r *raftd) buildLogger() (io.Writer, io.Closer) {
	if strings.EqualFold(r.cfg.LogFilepath, "stdout") {
		return os.Stdout, nil
	}
	if strings.EqualFold(r.cfg.LogFilepath, "stderr") {
		return os.Stderr, nil
	}
	tj := &timberjack.Logger{
		Filename:    r.cfg.LogFilepath,
		MaxSize:     r.cfg.LogMaxFileSize,
		MaxAge:      r.cfg.LogMaxAge,
		MaxBackups:  r.cfg.LogMaxBackups,
		LocalTime:   true,
		Compression: r.cfg.LogCompression,
	}
	return tj, tj
}

func (r *raftd) waitLeader(ctx context.Context) error {
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			t.Reset(time.Second)
			_, leaderID := r.Raft().LeaderWithID()
			if string(leaderID) != "" {
				r.l.Info().Str("leader_id", string(leaderID)).Msg("raft leader ready")
				return nil
			}

			r.l.Info().Msg("waiting raft leader")
		}
	}
}

func (r *raftd) SetCfg(cfg Cfg) {
	r.cfg = cfg
}

func (r *raftd) SetFSM(fsm raft.FSM) {
	r.fsm = fsm
}

func (r *raftd) HasLeader() bool {
	if r.r == nil {
		return false
	}
	_, leaderID := r.Raft().LeaderWithID()
	return string(leaderID) != ""
}

func (r *raftd) Self() string {
	return r.cfg.NodeID
}

func (r *raftd) Raft() *raft.Raft {
	return r.r
}

func (r *raftd) FSM() raft.FSM {
	return r.fsm
}

func (r *raftd) Nodes() ([]raft.Server, []string, []string, error) {
	if r.r == nil {
		return nil, nil, nil, ErrNotReady
	}
	f := r.r.GetConfiguration()
	err := f.Error()
	if err != nil {
		return nil, nil, nil, errs.Wrap(err, "get raft nodes failed")
	}

	c := f.Configuration()

	ids := make([]string, len(c.Servers))
	addrs := make([]string, len(c.Servers))
	for i, s := range c.Servers {
		ids[i] = string(s.ID)
		addrs[i] = string(s.Address)
	}

	return c.Servers, ids, addrs, nil
}

func (r *raftd) Node(id string) (raft.Server, error) {
	nodes, _, _, err := r.Nodes()
	if err != nil {
		return raft.Server{}, errs.Wrap(err, "get nodes failed")
	}
	for i := range nodes {
		if nodes[i].ID == raft.ServerID(id) {
			return nodes[i], nil
		}
	}
	return raft.Server{}, ErrNodeNotExists
}

func (r *raftd) OnFailedHeartbeat(f func(context.Context, string, time.Time)) {
	r.onFailedHeartbeat = append(r.onFailedHeartbeat, f)
}

func (r *raftd) OnResumedHeartbeat(f func(context.Context, string)) {
	r.onResumedHeartbeat = append(r.onResumedHeartbeat, f)
}

func (r *raftd) OnNodeRemoved(f func(context.Context, string, string)) {
	r.onNodeRemoved = append(r.onNodeRemoved, f)
}

func (r *raftd) OnNodeAdded(f func(context.Context, string, string)) {
	r.onNodeAdded = append(r.onNodeAdded, f)
}

func (r *raftd) AddNode(node Node, timeout time.Duration) error {
	err := v.Struct(&node)
	if err != nil {
		return errs.Wrap(err, "invalid node")
	}

	_, nodeIDs, nodeAddrs, err := r.Nodes()
	if err != nil {
		return errs.Wrap(err, "get nodes failed")
	}
	if slices.Contains(nodeIDs, node.ID) || slices.Contains(nodeAddrs, node.Addr()) {
		return ErrDuplicateNode
	}

	f := r.r.AddVoter(raft.ServerID(node.ID), raft.ServerAddress(node.Addr()), 0, timeout)
	err = f.Error()
	if err != nil {
		return errs.Wrap(err, "add node failed")
	}
	return nil
}

func (r *raftd) DelNode(node Node, timeout time.Duration) error {
	err := v.Struct(&node)
	if err != nil {
		return errs.Wrap(err, "invalid node")
	}
	err = r.checkNodeExists(node)
	if err != nil {
		return err
	}

	f := r.r.RemoveServer(raft.ServerID(node.ID), 0, timeout)
	err = f.Error()
	if err != nil {
		return errs.Wrap(err, "del node failed")
	}
	return nil
}

func (r *raftd) checkNodeExists(node Node) error {
	nodes, _, _, err := r.Nodes()
	if err != nil {
		return errs.Wrap(err, "get nodes failed")
	}

	for _, n := range nodes {
		if n.ID == raft.ServerID(node.ID) {
			if n.Address == raft.ServerAddress(node.Addr()) {
				return nil
			}
			return errs.Errorf("not expected node addr, request: %s, actual: %s", node.Addr(), n.Address)
		}
	}
	return ErrNodeNotExists
}

func (r *raftd) TransferLeadershipTo(node Node) error {
	err := v.Struct(&node)
	if err != nil {
		return errs.Wrap(err, "invalid node")
	}
	err = r.checkNodeExists(node)
	if err != nil {
		return err
	}

	f := r.r.LeadershipTransferToServer(raft.ServerID(node.ID), raft.ServerAddress(node.Addr()))
	err = f.Error()
	if err != nil {
		return errs.Wrap(err, "transfer leadership failed")
	}

	return nil
}

func (r *raftd) ApplyLog(p []byte) (any, error) {
	if r.r == nil {
		return nil, ErrNotReady
	}
	f := r.r.Apply(p, r.cfg.ApplyTimeout)
	if err := f.Error(); err != nil {
		r.l.Error().Int("log_size", len(p)).Err(err).Msg("failed to apply log to raft")
		return nil, errs.Wrap(err, "failed to apply log to raft")
	}

	resp := f.Response()
	if resp == nil {
		return nil, nil
	}

	if err, ok := resp.(error); ok {
		r.l.Error().Int("log_size", len(p)).Err(err).Msg("failed to apply log in fsm")
		return nil, errs.Wrap(err, "failed to apply log to raft")
	}
	return resp, nil
}

func (r *raftd) Snapshot() error {
	if r.r == nil {
		return ErrNotReady
	}

	f := r.r.Snapshot()
	err := f.Error()
	if err != nil {
		return errs.Wrap(err, "raft snapshot failed")
	}
	return nil
}

func (r *raftd) observe(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case o := <-r.obCh:
			r.l.Debug().Any("observation", o.Data).Msg("raft event observed")

			switch ob := o.Data.(type) {
			case raft.LeaderObservation:
				r.l.Info().Str("leader_id", string(ob.LeaderID)).Str("leader_addr", string(ob.LeaderAddr)).Msg("leader changed")
			case raft.PeerObservation:
				if ob.Removed {
					r.l.Info().Any("node", ob.Peer).Msg("node removed observed")
					for _, f := range r.onNodeRemoved {
						select {
						case <-ctx.Done():
							return
						default:
						}

						func() {
							defer func() {
								p := recover()
								if p != nil {
									r.l.Error().Err(errs.PanicToErr(p)).Msg("panic on call OnNodeRemoved")
								}
							}()

							f(ctx, string(ob.Peer.ID), string(ob.Peer.Address))
						}()
					}
				} else {
					r.l.Info().Any("node", ob.Peer).Msg("node added observed")
					for _, f := range r.onNodeAdded {
						select {
						case <-ctx.Done():
							return
						default:
						}

						func() {
							defer func() {
								p := recover()
								if p != nil {
									r.l.Error().Err(errs.PanicToErr(p)).Msg("panic on call OnNodeAdded")
								}
							}()

							f(ctx, string(ob.Peer.ID), string(ob.Peer.Address))
						}()
					}
				}
			case raft.FailedHeartbeatObservation:
				r.l.Warn().Str("node_id", string(ob.PeerID)).Str("last_contact", ob.LastContact.Format("2006-01-02 15:04:05.000000")).Msg("failed heartbeat observed")
				for _, f := range r.onFailedHeartbeat {
					select {
					case <-ctx.Done():
						return
					default:
					}

					func() {
						defer func() {
							p := recover()
							if p != nil {
								r.l.Error().Err(errs.PanicToErr(p)).Msg("panic on call OnFailedHeartbeat")
							}
						}()

						f(ctx, string(ob.PeerID), ob.LastContact)
					}()
				}

			case raft.ResumedHeartbeatObservation:
				r.l.Info().Str("node_id", string(ob.PeerID)).Msg("resumed heartbeat observed")
				for _, f := range r.onResumedHeartbeat {
					select {
					case <-ctx.Done():
						return
					default:
					}

					func() {
						defer func() {
							p := recover()
							if p != nil {
								r.l.Error().Err(errs.PanicToErr(p)).Msg("panic on call OnResumedHeartbeat")
							}
						}()

						f(ctx, string(ob.PeerID))
					}()
				}
			case raft.RaftState:
				r.l.Info().Str("state", ob.String()).Msg("raft state changed")
			case raft.RequestVoteRequest:
				r.l.Info().Any("req", ob).Msg("vote request observed")
			case raft.RequestPreVoteRequest:
				r.l.Info().Any("req", ob).Msg("pre vote request observed")
			}
		}
	}
}

func newRaft(cfg *Cfg, fsm raft.FSM, logger io.Writer) (r *raft.Raft, closers []io.Closer, err error) {
	rcfg := raft.DefaultConfig()
	rcfg.LocalID = raft.ServerID(cfg.NodeID)
	rcfg.HeartbeatTimeout = cfg.HeartbeatTimeout
	rcfg.ElectionTimeout = cfg.ElectionTimeout
	rcfg.CommitTimeout = cfg.CommitTimeout
	rcfg.SnapshotInterval = cfg.SnapshotInterval
	rcfg.SnapshotThreshold = cfg.SnapshotThreshold
	rcfg.LeaderLeaseTimeout = cfg.LeaderLeaseTimeout
	rcfg.ShutdownOnRemove = false
	rcfg.NoSnapshotRestoreOnStart = cfg.NoSnapshotRestoreOnStart
	rcfg.LogOutput = logger
	rcfg.LogLevel = cfg.LogLevel
	if cfg.ApplyLogBatchSize > 0 {
		rcfg.BatchApplyCh = true
		rcfg.MaxAppendEntries = cfg.ApplyLogBatchSize
	}

	var (
		ls     raft.LogStore
		stable raft.StableStore
		ss     *raft.FileSnapshotStore
		ts     raft.Transport
	)
	defer func() {
		if err == nil || r != nil {
			return
		}
		for _, c := range slices.Backward(closers) {
			_ = c.Close()
		}
		closers = nil
	}()

	resolvedAdvertiseAddr, err := net.ResolveTCPAddr("tcp", cfg.AdvertiseAddr)
	if err != nil {
		err = errs.Wrap(err, "failed to resolve advertise address")
		return
	}

	ts, err = raft.NewTCPTransport(cfg.ListenAddr, resolvedAdvertiseAddr, cfg.MaxConn, cfg.TransportTimeout, logger)
	if err != nil {
		err = errs.Wrap(err, "failed to create tcp transport")
		return
	}
	closers = append(closers, ts.(io.Closer))

	ls, err = raftboltdb.NewBoltStore(filepath.Join(cfg.DataDir, "log.db"))
	if err != nil {
		err = errs.Wrap(err, "failed to create raft boltdb log store")
		return
	}
	closers = append(closers, ls.(io.Closer))

	if cfg.ApplyLogCacheSize > 0 {
		ls, err = raft.NewLogCache(cfg.ApplyLogCacheSize, ls)
		if err != nil {
			err = errs.Wrap(err, "failed to create raft log cache")
			return
		}
	}

	stable, err = raftboltdb.NewBoltStore(filepath.Join(cfg.DataDir, "stable.db"))
	if err != nil {
		err = errs.Wrap(err, "failed to create raft boltdb stable store")
		return
	}
	closers = append(closers, stable.(io.Closer))

	ss, err = raft.NewFileSnapshotStore(filepath.Join(cfg.DataDir, "snapshot"), cfg.SnapshotRetainCount, logger)
	if err != nil {
		err = errs.Wrap(err, "failed to create snapshot store")
		return
	}

	r, err = raft.NewRaft(rcfg, fsm, ls, stable, ss, ts)
	if err != nil {
		err = errs.Wrap(err, "failed to create raft node")
		return
	}

	return
}
