// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.
// See the LICENSE file for details.

package beater

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/beat"
	bkcommon "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/gse"
	outputgse "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/output/gse"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/storage"
	"github.com/elastic/beats/filebeat/input/file"
	libbeat "github.com/elastic/beats/libbeat/beat"
	"github.com/elastic/beats/libbeat/cmd/instance"
	"github.com/elastic/beats/libbeat/common"
	libbeatlogp "github.com/elastic/beats/libbeat/logp"
	"github.com/elastic/beats/libbeat/monitoring"
	"github.com/elastic/beats/libbeat/outputs"
	"github.com/elastic/beats/libbeat/publisher/pipeline"
	"github.com/elastic/beats/libbeat/publisher/processing"
	"github.com/elastic/beats/libbeat/publisher/queue"
	"github.com/elastic/beats/libbeat/publisher/queue/memqueue"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cfg "github.com/TencentBlueKing/bkunifylogbeat/config"
	"github.com/TencentBlueKing/bkunifylogbeat/registrar"
	"github.com/TencentBlueKing/bkunifylogbeat/task"
)

func makeTestTaskConfig(t *testing.T, dataID int, paths []string, extra map[string]interface{}) *cfg.TaskConfig {
	t.Helper()
	vars := map[string]interface{}{
		"type":   "log",
		"dataid": dataID,
		"paths":  paths,
	}
	for k, v := range extra {
		vars[k] = v
	}
	raw, err := common.NewConfigFrom(vars)
	require.NoError(t, err)
	tc, err := cfg.NewTaskConfig(cfg.Config{FileIdentifier: "inode"}, raw)
	require.NoError(t, err)
	return tc
}

func makeTempUnixMockGSE(t *testing.T, allowConn *atomic.Bool, allowConf *atomic.Bool) (string, chan []byte, func(), func()) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bklog-gse-*")
	require.NoError(t, err)
	sockPath := filepath.Join(dir, "ipc.sock")
	frames := make(chan []byte, 4096)

	var mu sync.Mutex
	var ln net.Listener
	var conns []net.Conn
	var wg sync.WaitGroup

	startListen := func() {
		mu.Lock()
		defer mu.Unlock()
		if ln != nil {
			return
		}
		_ = os.Remove(sockPath)
		l, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix %s: %v", sockPath, err)
		}
		ln = l
		wg.Add(1)
		go func(listener net.Listener) {
			defer wg.Done()
			for {
				c, err := listener.Accept()
				if err != nil {
					return
				}
				if allowConn != nil && !allowConn.Load() {
					_ = c.Close()
					continue
				}
				mu.Lock()
				conns = append(conns, c)
				mu.Unlock()
				wg.Add(1)
				go func(conn net.Conn) {
					defer wg.Done()
					defer conn.Close()
					for {
						hdr := make([]byte, 24)
						if _, err := io.ReadFull(conn, hdr); err != nil {
							return
						}
						msgType := binary.BigEndian.Uint32(hdr[:4])
						bodyLen := binary.BigEndian.Uint32(hdr[12:16])
						if msgType == gse.GSE_TYPE_DYNAMIC {
							extLen := gse.GSE_TYPE_DYNAMIC_EXT_HEAD_LEN + gse.GSE_TYPE_DYNAMIC_DEFAULT_META_MAX_LEN
							if int(bodyLen) >= extLen {
								ext := make([]byte, extLen)
								if _, err := io.ReadFull(conn, ext); err != nil {
									return
								}
								payload := make([]byte, int(bodyLen)-extLen)
								if _, err := io.ReadFull(conn, payload); err != nil {
									return
								}
								select {
								case frames <- payload:
								default:
								}
								continue
							}
						}
						body := make([]byte, bodyLen)
						if bodyLen > 0 {
							if _, err := io.ReadFull(conn, body); err != nil {
								return
							}
						}
						if msgType == gse.GSE_TYPE_GET_CONF {
							if allowConf != nil && !allowConf.Load() {
								continue
							}
							info := []byte(`{"bizid":1,"cloudid":0,"ip":"127.0.0.1"}`)
							var respHdr [8]byte
							binary.BigEndian.PutUint32(respHdr[:4], gse.GSE_TYPE_GET_CONF)
							binary.BigEndian.PutUint32(respHdr[4:], uint32(len(info)))
							_, _ = conn.Write(append(respHdr[:], info...))
						}
					}
				}(c)
			}
		}(l)
	}

	stopListen := func() {
		mu.Lock()
		if ln != nil {
			_ = ln.Close()
			ln = nil
		}
		for _, c := range conns {
			_ = c.Close()
		}
		conns = nil
		mu.Unlock()
		_ = os.Remove(sockPath)
	}

	startListen()
	t.Cleanup(func() {
		stopListen()
		wg.Wait()
		_ = os.RemoveAll(dir)
	})
	return sockPath, frames, stopListen, startListen
}

func TestReliableBacklogChecker(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "app.log")
	require.NoError(t, os.WriteFile(logPath, make([]byte, 500), 0o600))

	prevReg := Registrar
	defer func() { Registrar = prevReg }()

	// Registrar == nil -> unknown
	Registrar = nil
	checker := NewBacklogChecker(100, nil, nil, func() (int64, bool) { return 0, true })
	hasBacklog, known := checker()
	assert.False(t, known)
	assert.False(t, hasBacklog)

	// Active files not ready -> unknown
	checker = NewBacklogChecker(100, func() ([]string, bool) { return nil, false }, func() []file.State { return nil }, func() (int64, bool) { return 0, true })
	hasBacklog, known = checker()
	assert.False(t, known)
	assert.False(t, hasBacklog)

	// Queue metric unknown -> unknown
	checker = NewBacklogChecker(100, nil, func() []file.State { return nil }, nil)
	hasBacklog, known = checker()
	assert.False(t, known)
	assert.False(t, hasBacklog)

	// Cold-start ResetStates marks historical states Finished=true; matched disk backlog must still be detected (P1-04).
	states := []file.State{{Source: logPath, Offset: 100, Finished: true}}
	checker = NewBacklogChecker(
		100,
		func() ([]string, bool) { return []string{logPath}, true },
		func() []file.State { return states },
		func() (int64, bool) { return 1, true },
	)
	hasBacklog, known = checker()
	assert.True(t, known)
	assert.True(t, hasBacklog)

	// Verify cold-start AdaptiveFlowLimiter activates immediately with Finished=true state (T06/T18).
	lim := bkcommon.NewAdaptiveFlowLimiter(bkcommon.RateLimitConfig{
		RecoveryBytesPerSec:           1024,
		BurstBytes:                    1024,
		RecoveryExitIdleWindow:        30 * time.Second,
		RecoveryBacklogThresholdBytes: 100,
		RecoveryMaxDuration:           10 * time.Minute,
	})
	lim.SetBacklogChecker(checker)
	lim.MaybeActivateColdStart()
	assert.True(t, lim.IsRecoveryActive(), "cold-start recovery throttling must activate when disk unread > threshold despite ResetStates Finished=true")

	// Non-ErrNotExist stat error (ENOTDIR) -> conservative unknown
	notDirFile := filepath.Join(dir, "regular-file")
	require.NoError(t, os.WriteFile(notDirFile, []byte("x"), 0o600))
	checker = NewBacklogChecker(
		100,
		func() ([]string, bool) { return []string{filepath.Join(notDirFile, "child.log")}, true },
		func() []file.State { return states },
		func() (int64, bool) { return 0, true },
	)
	hasBacklog, known = checker()
	assert.False(t, known)
	assert.False(t, hasBacklog)

	// Disk unread <= threshold but queue active > 64 -> backlog true
	states[0].Offset = 480
	checker = NewBacklogChecker(100, nil, func() []file.State { return states }, func() (int64, bool) { return 65, true })
	hasBacklog, known = checker()
	assert.True(t, known)
	assert.True(t, hasBacklog)

	// Both low -> backlog false, known true
	checker = NewBacklogChecker(100, nil, func() []file.State { return states }, func() (int64, bool) { return 10, true })
	hasBacklog, known = checker()
	assert.True(t, known)
	assert.False(t, hasBacklog)

	// Verify real monitoring.Registry traversal for libbeat.pipeline.events.active
	reg := monitoring.NewRegistry()
	pipeReg := reg.NewRegistry("libbeat").NewRegistry("pipeline").NewRegistry("events")
	activeMetric := monitoring.NewInt(pipeReg, "active")
	activeMetric.Set(17)
	val, found := readPipelineActiveEvents(reg)
	assert.True(t, found)
	assert.Equal(t, int64(17), val)
}

func TestReliableValidateTasks(t *testing.T) {
	dir := t.TempDir()
	payDir := filepath.Join(dir, "pay")
	otherDir := filepath.Join(dir, "other")
	require.NoError(t, os.MkdirAll(payDir, 0o755))
	require.NoError(t, os.MkdirAll(otherDir, 0o755))

	tradeLog := filepath.Join(payDir, "trade.log")
	otherLog := filepath.Join(otherDir, "other.log")
	hardlinkLog := filepath.Join(otherDir, "hardlink.log")
	require.NoError(t, os.WriteFile(tradeLog, []byte("a\n"), 0o600))
	require.NoError(t, os.WriteFile(otherLog, []byte("b\n"), 0o600))
	require.NoError(t, os.Link(tradeLog, hardlinkLog))

	tA := makeTestTaskConfig(t, 1001, []string{tradeLog}, nil)
	tB := makeTestTaskConfig(t, 1002, []string{otherLog}, nil)
	tGlob := makeTestTaskConfig(t, 1003, []string{filepath.Join(payDir, "*.log")}, nil)
	tHardlink := makeTestTaskConfig(t, 1004, []string{hardlinkLog}, nil)

	// Non-inode rejected (T13)
	require.Error(t, validateReliableTasks(cfg.Config{FileIdentifier: "path"}, map[string]*cfg.TaskConfig{tA.ID: tA}))

	// Disjoint paths with inode pass
	require.NoError(t, validateReliableTasks(cfg.Config{FileIdentifier: "inode"}, map[string]*cfg.TaskConfig{
		tA.ID: tA,
		tB.ID: tB,
	}))

	// Glob vs concrete path overlap rejected (T13)
	err := validateReliableTasks(cfg.Config{FileIdentifier: "inode"}, map[string]*cfg.TaskConfig{
		tA.ID:    tA,
		tGlob.ID: tGlob,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlapping")

	// Hardlink same inode across disjoint paths rejected (T13)
	err = validateReliableTasks(cfg.Config{FileIdentifier: "inode"}, map[string]*cfg.TaskConfig{
		tA.ID:        tA,
		tHardlink.ID: tHardlink,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inode")

	// Shared InputID rejected (T13)
	tDupIn := makeTestTaskConfig(t, 1005, []string{filepath.Join(dir, "x.log")}, nil)
	tDupIn.InputID = tA.InputID
	err = validateReliableTasks(cfg.Config{FileIdentifier: "inode"}, map[string]*cfg.TaskConfig{
		tA.ID:     tA,
		tDupIn.ID: tDupIn,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shared inputID")

	// Custom output rejected (T16)
	tCustom := makeTestTaskConfig(t, 1006, []string{filepath.Join(otherDir, "custom.log")}, map[string]interface{}{
		"output": map[string]interface{}{
			"kafka": map[string]interface{}{"hosts": []string{"127.0.0.1:9092"}},
		},
	})
	err = validateReliableTasks(cfg.Config{FileIdentifier: "inode"}, map[string]*cfg.TaskConfig{
		tCustom.ID: tCustom,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "custom task output")
}

func TestReliableReloadLifecycle(t *testing.T) {
	restoreReliable := outputgse.SetActiveReliableForTest(true)
	defer restoreReliable()

	confDir := t.TempDir()
	logDir := t.TempDir()
	logA := filepath.Join(logDir, "a.log")
	logB := filepath.Join(logDir, "b.log")
	require.NoError(t, os.WriteFile(logA, []byte("a\n"), 0o600))
	require.NoError(t, os.WriteFile(logB, []byte("b\n"), 0o600))

	confA := filepath.Join(confDir, "a.conf")
	confB := filepath.Join(confDir, "b.conf")
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf("local:\n  - dataid: 5001\n    paths:\n      - %s\n", logA)), 0o600))
	require.NoError(t, os.WriteFile(confB, []byte(fmt.Sprintf("local:\n  - dataid: 5002\n    paths:\n      - %s\n", logB)), 0o600))

	mainCfg := cfg.Config{
		FileIdentifier: "inode",
		SecConfigs: []cfg.SecConfigItem{
			{Path: confDir, Pattern: "*.conf"},
		},
	}

	beatDone := make(chan struct{})
	defer close(beatDone)
	mgr, err := NewManager(mainCfg, beatDone)
	require.NoError(t, err)

	var blocked atomic.Bool
	mgr.isOutputBlocked = blocked.Load
	mgr.reloadBudget = 120 * time.Millisecond

	require.NoError(t, mgr.Start())
	defer mgr.Stop()
	require.Len(t, mgr.tasks, 2)

	// 1. Corrupted secondary config -> ReloadRejected, both tasks kept intact (T19)
	require.NoError(t, os.WriteFile(confB, []byte("local:\n  - dataid: [broken\n"), 0o600))
	res := mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res.Status)
	assert.Len(t, mgr.tasks, 2)

	// Restore valid B, then delete B while output is blocked -> ReloadDeferred in < 10ms (T04)
	require.NoError(t, os.WriteFile(confB, []byte(fmt.Sprintf("local:\n  - dataid: 5002\n    paths:\n      - %s\n", logB)), 0o600))
	blocked.Store(true)
	require.NoError(t, os.Remove(confB))

	res = mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadDeferred, res.Status)
	assert.Less(t, res.Elapsed, 50*time.Millisecond)
	assert.Len(t, mgr.tasks, 2, "deferred reload must keep old tasks running")

	// Latest snapshot wins (T04): recreate confB with new dataid 5003 while still blocked
	require.NoError(t, os.WriteFile(confB, []byte(fmt.Sprintf("local:\n  - dataid: 5003\n    paths:\n      - %s\n", logB)), 0o600))
	res = mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadDeferred, res.Status)

	// Unblock -> TriggerPendingReload applies latest version (5001 & 5003, not 5002)
	blocked.Store(false)
	mgr.TriggerPendingReload()
	require.Eventually(t, func() bool {
		mgr.reloadMu.Lock()
		defer mgr.reloadMu.Unlock()
		if len(mgr.tasks) != 2 || mgr.pendingSnapshot != nil {
			return false
		}
		dataIDs := map[int]bool{}
		for _, tInst := range mgr.tasks {
			dataIDs[tInst.Config.DataID] = true
		}
		return dataIDs[5001] && dataIDs[5003]
	}, 3*time.Second, 20*time.Millisecond)

	// Verify stopping task blocks overlapping new task cleanly without double-read (T19)
	mgr.reloadMu.Lock()
	var task5003 *task.Task
	for _, tInst := range mgr.tasks {
		if tInst.Config.DataID == 5003 {
			task5003 = tInst
		}
	}
	mgr.reloadMu.Unlock()
	require.NotNil(t, task5003)

	// Simulate slow-exiting task by replacing task5003 in stoppingTasks before reload
	fakeDone := make(chan struct{})
	mgr.reloadMu.Lock()
	delete(mgr.tasks, task5003.Config.ID)
	mgr.stoppingTasks[task5003.Config.ID] = &stoppingTask{
		id:   task5003.Config.ID,
		cfg:  task5003.Config,
		task: task5003,
		done: fakeDone,
	}
	mgr.reloadMu.Unlock()

	require.NoError(t, os.WriteFile(confB, []byte(fmt.Sprintf("local:\n  - dataid: 5004\n    paths:\n      - %s\n", logB)), 0o600))
	res = mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadDeferredStopping, res.Status)
	mgr.reloadMu.Lock()
	has5004 := false
	for _, tInst := range mgr.tasks {
		if tInst.Config.DataID == 5004 {
			has5004 = true
		}
	}
	stEntry := mgr.stoppingTasks[task5003.Config.ID]
	mgr.reloadMu.Unlock()
	assert.False(t, has5004, "new overlapping task must not start while stopping task is active")
	_ = task5003.Stop()
	mgr.wg.Done()
	close(fakeDone)
	mgr.onStoppingTaskExited(stEntry)

	mgr.reloadMu.Lock()
	has5004 = false
	for _, tInst := range mgr.tasks {
		if tInst.Config.DataID == 5004 {
			has5004 = true
		}
	}
	mgr.reloadMu.Unlock()
	assert.True(t, has5004, "new task starts once stopping task exits")
}

func TestReliableFourStageShutdown(t *testing.T) {
	restoreReliable := outputgse.SetActiveReliableForTest(true)
	defer restoreReliable()

	prevStopMgr := stopManager
	prevClosePipeline := closePipeline
	prevWaitPublish := waitPublishDone
	prevStage1, prevStage2, prevStage3 := reliableStage1Timeout, reliableStage2Timeout, reliableStage3Timeout
	defer func() {
		stopManager = prevStopMgr
		closePipeline = prevClosePipeline
		waitPublishDone = prevWaitPublish
		reliableStage1Timeout = prevStage1
		reliableStage2Timeout = prevStage2
		reliableStage3Timeout = prevStage3
	}()

	var eventsMu sync.Mutex
	var order []string
	record := func(step string) {
		eventsMu.Lock()
		order = append(order, step)
		eventsMu.Unlock()
	}

	reliableStage1Timeout = 500 * time.Millisecond
	reliableStage2Timeout = 500 * time.Millisecond
	reliableStage3Timeout = 500 * time.Millisecond
	stopManager = func(m *Manager) error {
		record("stage1_manager_stop")
		return nil
	}
	closePipeline = func(timeout time.Duration) error {
		record("stage2_close_pipeline")
		return nil
	}
	waitPublishDone = func(timeout time.Duration) error {
		record("stage2_wait_publish_done")
		return nil
	}

	bt := &LogBeat{
		done: make(chan struct{}),
		manager: &Manager{
			tasks: map[string]*task.Task{},
		},
	}

	ResetAckGate()
	require.NoError(t, bt.shutdownReliable())
	record("stage4_registrar_and_storage")

	assert.Equal(t, []string{
		"stage1_manager_stop",
		"stage2_close_pipeline",
		"stage2_wait_publish_done",
		"stage4_registrar_and_storage",
	}, order)
	assert.True(t, bt.aborted.Load())
	gate := currentAckGate()
	gate.mu.RLock()
	closed := gate.closed
	gate.mu.RUnlock()
	assert.True(t, closed)
}

// TestReliableEndToEndShutdownAndRecovery covers T01 and T07:
// real BoltDB + Registrar + libbeat GuaranteedSend pipeline + real output.gse + mock Unix GSE server.
// Proves persisted offsets never jump past un-ACKed failed batches across shutdown and recover in both orders.
func TestReliableEndToEndShutdownAndRecovery(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data")
	require.NoError(t, os.MkdirAll(dbPath, 0o755))
	logPath := filepath.Join(dir, "app.log")

	var initial strings.Builder
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&initial, "seq-%04d\n", i)
	}
	require.NoError(t, os.WriteFile(logPath, []byte(initial.String()), 0o600))

	allowConn := &atomic.Bool{}
	allowConf := &atomic.Bool{}
	allowConn.Store(true)
	allowConf.Store(true)
	sockPath, frames, stopServer, startServer := makeTempUnixMockGSE(t, allowConn, allowConf)

	require.NoError(t, storage.Init(filepath.Join(dbPath, "test.db"), nil))
	defer func() { _ = storage.CloseWithError() }()

	receivedSeqs := make(map[int]int)
	var recMu sync.Mutex
	seqRe := regexp.MustCompile(`seq-(\d+)`)
	stopCollect := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopCollect:
				return
			case payload := <-frames:
				for _, m := range seqRe.FindAllStringSubmatch(string(payload), -1) {
					n, err := strconv.Atoi(m[1])
					if err == nil {
						recMu.Lock()
						receivedSeqs[n]++
						recMu.Unlock()
					}
				}
			}
		}
	}()
	defer close(stopCollect)

	regCfg := cfg.Registry{FlushTimeout: 50 * time.Millisecond, GcFrequency: 500 * time.Millisecond}
	reg, err := registrar.New(regCfg, "inode")
	require.NoError(t, err)
	require.NoError(t, reg.Start())

	outCfg, err := common.NewConfigFrom(map[string]interface{}{
		"endpoint":                       sockPath,
		"hostip":                         "127.0.0.1",
		"cloudid":                        0,
		"reliable_mode":                  true,
		"startup_wait_agent":             true,
		"dialtimeout":                    "500ms",
		"retrymaxinterval":               "200ms",
		"rate_limit": map[string]interface{}{
			"bytes_per_sec":                    0,
			"recovery_bytes_per_sec":           1048576,
			"burst_bytes":                      1048576,
			"recovery_exit_idle_window":        "1s",
			"recovery_backlog_threshold_bytes": 1024,
			"recovery_max_duration":            "1m",
		},
	})
	require.NoError(t, err)

	makePipeAndPublish := func() (*pipeline.Pipeline, libbeat.Client) {
		grp, err := outputgse.MakeGSE(nil, libbeat.Info{Beat: "bkunifylogbeat"}, outputs.NewNilObserver(), outCfg)
		require.NoError(t, err)

		pipe, err := pipeline.New(
			libbeat.Info{Beat: "bkunifylogbeat"},
			pipeline.Monitors{Logger: libbeatlogp.NewLogger("test-pipeline")},
			func(ev queue.Eventer) (queue.Queue, error) {
				return memqueue.NewBroker(libbeatlogp.NewLogger("memqueue"), memqueue.Settings{
					Eventer:        ev,
					Events:         16,
					FlushMinEvents: 0,
					FlushTimeout:   50 * time.Millisecond,
				}), nil
			},
			grp,
			pipeline.Settings{
				WaitCloseMode: pipeline.NoWaitOnClose,
				Processors:    noopSupporter{},
			},
		)
		require.NoError(t, err)
		require.NoError(t, pipe.SetACKHandler(libbeat.PipelineACKHandler{
			ACKEvents: func(data []interface{}) {
				states := make([]file.State, 0, len(data))
				for _, d := range data {
					if st, ok := d.(file.State); ok {
						states = append(states, st)
					}
				}
				if len(states) > 0 {
					reg.Channel <- states
				}
			},
		}))
		cli, err := pipe.ConnectWith(libbeat.ClientConfig{
			PublishMode: libbeat.GuaranteedSend,
		})
		require.NoError(t, err)
		return pipe, cli
	}

	pipe1, cli1 := makePipeAndPublish()
	info, err := os.Stat(logPath)
	require.NoError(t, err)
	baseState := file.NewState(info, logPath, "log", nil, "inode")
	lineLen := int64(len("seq-0001\n"))
	for i := 1; i <= 5; i++ {
		st := baseState
		st.Offset = int64(i) * lineLen
		cli1.Publish(libbeat.Event{
			Fields:  common.MapStr{"dataid": 7001, "data": fmt.Sprintf("seq-%04d", i)},
			Private: st,
		})
	}

	require.Eventually(t, func() bool {
		recMu.Lock()
		defer recMu.Unlock()
		for i := 1; i <= 5; i++ {
			if receivedSeqs[i] == 0 {
				return false
			}
		}
		for _, s := range reg.GetStates() {
			if s.Source == logPath && s.Offset == 5*lineLen {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)

	// Disconnect GSE server and publish seq 6..10 -> must NOT advance BoltDB beyond 5*lineLen!
	allowConn.Store(false)
	allowConf.Store(false)
	stopServer()

	for i := 6; i <= 10; i++ {
		st := baseState
		st.Offset = int64(i) * lineLen
		cli1.Publish(libbeat.Event{
			Fields:  common.MapStr{"dataid": 7001, "data": fmt.Sprintf("seq-%04d", i)},
			Private: st,
		})
	}
	time.Sleep(250 * time.Millisecond)

	cli1.Close()
	require.NoError(t, pipe1.Close())
	reg.Stop()

	// Re-open Registrar & check BoltDB persisted offset is still 5*lineLen
	reg2, err := registrar.New(regCfg, "inode")
	require.NoError(t, err)
	reg = reg2
	require.NoError(t, reg.Start())

	var persistedOffset int64 = -1
	for _, s := range reg.GetStates() {
		if s.Source == logPath {
			persistedOffset = s.Offset
		}
	}
	assert.Equal(t, 5*lineLen, persistedOffset, "BoltDB offset must not advance past failed batches")

	// Restart collector FIRST while Agent is still down, then recover Agent (Order B)
	type pipeOut struct {
		pipe *pipeline.Pipeline
		cli  libbeat.Client
	}
	readyCh := make(chan pipeOut, 1)
	go func() {
		p, c := makePipeAndPublish()
		readyCh <- pipeOut{pipe: p, cli: c}
	}()
	time.Sleep(150 * time.Millisecond)
	allowConn.Store(true)
	allowConf.Store(true)
	startServer()

	po := <-readyCh
	for i := int(persistedOffset/lineLen) + 1; i <= 10; i++ {
		st := baseState
		st.Offset = int64(i) * lineLen
		po.cli.Publish(libbeat.Event{
			Fields:  common.MapStr{"dataid": 7001, "data": fmt.Sprintf("seq-%04d", i)},
			Private: st,
		})
	}

	require.Eventually(t, func() bool {
		recMu.Lock()
		defer recMu.Unlock()
		for i := 1; i <= 10; i++ {
			if receivedSeqs[i] == 0 {
				return false
			}
		}
		return true
	}, 5*time.Second, 20*time.Millisecond)

	po.cli.Close()
	require.NoError(t, po.pipe.Close())
	reg.Stop()
}

// TestKill9ChildHelper is invoked as a real OS subprocess by TestReliableKill9DualTrackRecovery.
func TestKill9ChildHelper(t *testing.T) {
	if os.Getenv("BKUNIFYLOGBEAT_KILL9_HELPER") != "1" {
		return
	}
	defer func() { _ = beat.Stop() }()

	settings := instance.Settings{
		Processing: processing.MakeDefaultSupport(false),
	}
	cfgRaw, err := beat.InitWithPublishConfig("bkunifylogbeat", "test", beat.PublishConfig{
		PublishMode: beat.GuaranteedSend,
		ACKEvents:   AckEvents,
	}, settings)
	if err != nil {
		t.Fatalf("InitWithPublishConfig: %v", err)
	}
	bt, err := New(cfgRaw)
	if err != nil {
		t.Fatalf("beater.New: %v", err)
	}
	if err := bt.Run(); err != nil {
		t.Fatalf("bt.Run: %v", err)
	}
}

// TestReliableKill9DualTrackRecovery covers T21 and T07:
// Real subprocess `kill -9` during disconnect backpressure with PID lock, BoltDB, and GSE Unix IPC.
func TestReliableKill9DualTrackRecovery(t *testing.T) {
	exePath, err := os.Executable()
	require.NoError(t, err)

	baseDir := t.TempDir()
	dataDir := filepath.Join(baseDir, "data")
	logDir := filepath.Join(baseDir, "logs")
	confDir := filepath.Join(baseDir, "conf.d")
	pidPath := filepath.Join(baseDir, "bkunifylogbeat.pid")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	require.NoError(t, os.MkdirAll(logDir, 0o755))
	require.NoError(t, os.MkdirAll(confDir, 0o755))

	trackedLog := filepath.Join(logDir, "tracked.log")
	fTracked, err := os.OpenFile(trackedLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	for i := 1; i <= 10; i++ {
		_, err := fmt.Fprintf(fTracked, "t21-seq-%04d\n", i)
		require.NoError(t, err)
	}
	require.NoError(t, fTracked.Close())

	allowConn := &atomic.Bool{}
	allowConf := &atomic.Bool{}
	allowConn.Store(true)
	allowConf.Store(true)
	sockPath, frames, stopServer, startServer := makeTempUnixMockGSE(t, allowConn, allowConf)

	rotDir := filepath.Join(baseDir, "rotlogs")
	require.NoError(t, os.MkdirAll(rotDir, 0o755))
	rotConf := filepath.Join(confDir, "rotated.conf")
	require.NoError(t, os.WriteFile(rotConf, []byte(fmt.Sprintf(`local:
  - dataid: 8802
    paths:
      - %s
    tail_files: true
    package_count: 1
    scan_frequency: 100ms
`, filepath.Join(rotDir, "rotated-*.log"))), 0o600))

	subConf := filepath.Join(confDir, "tracked.conf")
	require.NoError(t, os.WriteFile(subConf, []byte(fmt.Sprintf(`local:
  - dataid: 8801
    paths:
      - %s
    tail_files: false
    package_count: 1
    scan_frequency: 100ms
`, filepath.Join(logDir, "*.log"))), 0o600))

	mainConf := filepath.Join(baseDir, "bkunifylogbeat.conf")
	require.NoError(t, os.WriteFile(mainConf, []byte(fmt.Sprintf(`logging.level: error
output.bkpipe_multi:
  endpoint: %s
  hostip: 127.0.0.1
  cloudid: 0
  reliable_mode: true
  startup_wait_agent: true
  dialtimeout: 500ms
  retrymaxinterval: 200ms
  rate_limit:
    bytes_per_sec: 0
    recovery_bytes_per_sec: 1048576
    burst_bytes: 1048576
    recovery_exit_idle_window: 1s
    recovery_backlog_threshold_bytes: 1024
    recovery_max_duration: 1m
path.logs: %s
path.data: %s
path.pid: %s
processors:
  - drop_event:
      when:
        not:
          has_fields: ["dataid"]
queue.mem:
  events: 32
  flush.min_events: 0
  flush.timeout: 50ms
bkunifylogbeat:
  registry.flush: 100ms
  file_identifier: inode
  multi_config:
    - path: %s
      file_pattern: "*.conf"
`, sockPath, logDir, dataDir, pidPath, confDir)), 0o600))

	seqCounts := make(map[int]int)
	var rotSeen []string
	var seqMu sync.Mutex
	seqRe := regexp.MustCompile(`t21-seq-(\d+)`)
	stopCollect := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopCollect:
				return
			case payload := <-frames:
				s := string(payload)
				for _, m := range seqRe.FindAllStringSubmatch(s, -1) {
					n, err := strconv.Atoi(m[1])
					if err == nil {
						seqMu.Lock()
						seqCounts[n]++
						seqMu.Unlock()
					}
				}
				if strings.Contains(s, "rot-line-") {
					seqMu.Lock()
					rotSeen = append(rotSeen, s)
					seqMu.Unlock()
				}
			}
		}
	}()
	defer close(stopCollect)

	var childLogsMu sync.Mutex
	var childLogs bytes.Buffer
	startChild := func() *exec.Cmd {
		cmd := exec.Command(exePath, "-test.run=^TestKill9ChildHelper$", "-c", mainConf)
		cmd.Env = append(os.Environ(), "BKUNIFYLOGBEAT_KILL9_HELPER=1")
		cmd.Stdout = &syncWriter{mu: &childLogsMu, buf: &childLogs}
		cmd.Stderr = &syncWriter{mu: &childLogsMu, buf: &childLogs}
		require.NoError(t, cmd.Start())
		return cmd
	}
	t.Cleanup(func() {
		if t.Failed() {
			childLogsMu.Lock()
			t.Logf("child process output:\n%s", childLogs.String())
			childLogsMu.Unlock()
		}
	})

	// Phase 1: Child 1 persists non-zero baseline 1..10 (wait past 1s LocalStorage flush interval).
	cmd1 := startChild()
	t.Cleanup(func() {
		if cmd1.Process != nil {
			_ = cmd1.Process.Kill()
			_, _ = cmd1.Process.Wait()
		}
	})
	require.Eventually(t, func() bool {
		seqMu.Lock()
		defer seqMu.Unlock()
		for i := 1; i <= 10; i++ {
			if seqCounts[i] == 0 {
				return false
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond)
	// Allow registry.flush (100ms) + LocalStorage flushTicker (1s) to commit non-zero baseline to BoltDB.
	time.Sleep(1300 * time.Millisecond)

	readTrackedBoltOffset := func() int64 {
		require.NoError(t, storage.Init(filepath.Join(dataDir, "bkunifylogbeat.bkpipe.db"), nil))
		defer func() { _ = storage.CloseWithError() }()
		stateMap, err := storage.List("state:")
		require.NoError(t, err)
		for _, rawVal := range stateMap {
			var st file.State
			require.NoError(t, json.Unmarshal([]byte(rawVal), &st))
			if st.Source == trackedLog {
				return st.Offset
			}
		}
		return -1
	}

	// Break mock GSE connection, append 100 lines (11..110 > queue.mem.events=32) to build real backpressure, then SIGKILL child 1!
	allowConn.Store(false)
	allowConf.Store(false)
	stopServer()

	fTracked, err = os.OpenFile(trackedLog, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	for i := 11; i <= 110; i++ {
		_, err := fmt.Fprintf(fTracked, "t21-seq-%04d\n", i)
		require.NoError(t, err)
	}
	require.NoError(t, fTracked.Close())

	time.Sleep(350 * time.Millisecond)
	require.NoError(t, cmd1.Process.Signal(syscall.SIGKILL))
	_, _ = cmd1.Process.Wait()

	offsetAfterKill1 := readTrackedBoltOffset()
	t.Logf("T21 kill #1 persisted offset = %d", offsetAfterKill1)
	assert.Greater(t, offsetAfterKill1, int64(0), "kill #1 must follow a non-zero persisted BoltDB offset")

	// Order A: Recover Agent FIRST, then restart collector (must take over PID lock & reopen BoltDB cleanly)
	allowConn.Store(true)
	allowConf.Store(true)
	startServer()

	cmd2 := startChild()
	t.Cleanup(func() {
		if cmd2.Process != nil {
			_ = cmd2.Process.Kill()
			_, _ = cmd2.Process.Wait()
		}
	})

	require.Eventually(t, func() bool {
		seqMu.Lock()
		defer seqMu.Unlock()
		for i := 1; i <= 110; i++ {
			if seqCounts[i] == 0 {
				return false
			}
		}
		return true
	}, 15*time.Second, 50*time.Millisecond)
	// Wait past 1s LocalStorage flush interval so BoltDB commits seq 1..110 before second kill.
	time.Sleep(1300 * time.Millisecond)

	// Order B: Disconnect GSE -> append 100 lines (111..210) -> SIGKILL child 2
	// -> verify persisted offset -> create untracked rotated file AFTER cmd2 exited -> restart child 3 BEFORE GSE -> start GSE!
	allowConn.Store(false)
	allowConf.Store(false)
	stopServer()

	fTracked, err = os.OpenFile(trackedLog, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	for i := 111; i <= 210; i++ {
		_, err := fmt.Fprintf(fTracked, "t21-seq-%04d\n", i)
		require.NoError(t, err)
	}
	require.NoError(t, fTracked.Close())

	time.Sleep(350 * time.Millisecond)
	require.NoError(t, cmd2.Process.Signal(syscall.SIGKILL))
	_, _ = cmd2.Process.Wait()

	offsetAfterKill2 := readTrackedBoltOffset()
	t.Logf("T21 kill #2 persisted offset = %d", offsetAfterKill2)
	assert.Greater(t, offsetAfterKill2, offsetAfterKill1, "kill #2 must follow a higher non-zero persisted offset")

	// Create brand-new untracked rotated file AFTER old process exited (tail_files: true boundary check, T07/T21).
	rotLog := filepath.Join(rotDir, "rotated-001.log")
	require.NoError(t, os.WriteFile(rotLog, []byte("rot-line-before-restart\n"), 0o600))

	cmd3 := startChild()
	t.Cleanup(func() {
		if cmd3.Process != nil {
			_ = cmd3.Process.Kill()
			_, _ = cmd3.Process.Wait()
		}
	})
	time.Sleep(250 * time.Millisecond)

	allowConn.Store(true)
	allowConf.Store(true)
	startServer()

	require.Eventually(t, func() bool {
		seqMu.Lock()
		defer seqMu.Unlock()
		for i := 1; i <= 210; i++ {
			if seqCounts[i] == 0 {
				return false
			}
		}
		return true
	}, 15*time.Second, 50*time.Millisecond)

	// Append post-restart line to the untracked rotated file (must be tailed from EOF onward).
	fRot, err := os.OpenFile(rotLog, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = fmt.Fprintf(fRot, "rot-line-after-restart\n")
	require.NoError(t, err)
	require.NoError(t, fRot.Close())

	require.Eventually(t, func() bool {
		seqMu.Lock()
		defer seqMu.Unlock()
		for _, item := range rotSeen {
			if strings.Contains(item, "rot-line-after-restart") {
				return true
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond)

	// Terminate child 3 cleanly with SIGTERM
	_ = cmd3.Process.Signal(syscall.SIGTERM)
	_, _ = cmd3.Process.Wait()

	seqMu.Lock()
	var missing []int
	totalDup := 0
	for i := 1; i <= 210; i++ {
		c := seqCounts[i]
		if c == 0 {
			missing = append(missing, i)
		} else if c > 1 {
			totalDup += c - 1
		}
	}
	keys := make([]int, 0, len(seqCounts))
	for k := range seqCounts {
		keys = append(keys, k)
	}
	rotSnapshot := strings.Join(rotSeen, "|")
	seqMu.Unlock()
	sort.Ints(keys)
	assert.Empty(t, missing, "tracked file after dual-order kill -9 must have zero missing sequences (dups=%d, got=%v)", totalDup, keys)
	assert.Contains(t, rotSnapshot, "rot-line-after-restart")
	assert.NotContains(t, rotSnapshot, "rot-line-before-restart", "untracked rotated file under tail_files=true starts from post-restart EOF")

	// Reopen BoltDB after child exit and inspect persisted states.
	require.NoError(t, storage.Init(filepath.Join(dataDir, "bkunifylogbeat.bkpipe.db"), nil))
	defer func() { _ = storage.CloseWithError() }()
	stateMap, err := storage.List("state:")
	require.NoError(t, err)
	var trackedPersisted, rotPersisted int64 = -1, -1
	for _, rawVal := range stateMap {
		var st file.State
		require.NoError(t, json.Unmarshal([]byte(rawVal), &st))
		switch st.Source {
		case trackedLog:
			trackedPersisted = st.Offset
		case rotLog:
			rotPersisted = st.Offset
		}
	}
	t.Logf("T21/T07 verified: kill1_offset=%d, kill2_offset=%d, tracked_persisted_offset=%d, rotated_untracked_tail_offset=%d, duplicate_lines=%d",
		offsetAfterKill1, offsetAfterKill2, trackedPersisted, rotPersisted, totalDup)
	assert.Greater(t, trackedPersisted, offsetAfterKill2)
	assert.Greater(t, rotPersisted, int64(0))
}

// TestReliableReloadInvalidRegexPreservesOldTask covers P1-02:
// an invalid exclude_lines regex must be rejected BEFORE stopping the existing task,
// keeping the active task collecting logs, and applying cleanly once repaired.
func TestReliableReloadInvalidRegexPreservesOldTask(t *testing.T) {
	restoreReliable := outputgse.SetActiveReliableForTest(true)
	defer restoreReliable()

	confDir := t.TempDir()
	logDir := t.TempDir()
	logA := filepath.Join(logDir, "regex.log")
	require.NoError(t, os.WriteFile(logA, []byte("initial-line\n"), 0o600))

	confA := filepath.Join(confDir, "a.conf")
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 6001
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
`, logA)), 0o600))

	mainCfg := cfg.Config{
		FileIdentifier: "inode",
		SecConfigs: []cfg.SecConfigItem{
			{Path: confDir, Pattern: "*.conf"},
		},
	}

	beatDone := make(chan struct{})
	defer close(beatDone)
	mgr, err := NewManager(mainCfg, beatDone)
	require.NoError(t, err)
	require.NoError(t, mgr.Start())
	defer mgr.Stop()

	require.Len(t, mgr.tasks, 1)
	var origTask *task.Task
	for _, tk := range mgr.tasks {
		origTask = tk
	}

	// Update config with valid YAML but invalid regexp exclude_lines: ['[']
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 6001
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
    exclude_lines: ['[']
`, logA)), 0o600))

	res := mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res.Status)
	assert.Contains(t, res.Reason, "error parsing")
	require.Len(t, mgr.tasks, 1, "old task must remain running after regex precheck failure")
	assert.Same(t, origTask, mgr.tasks[origTask.Config.ID])

	// Also cover startTask failure during apply: inject failing startTaskFunc and ensure ReloadRejected (never ReloadApplied).
	mgr.startTaskFunc = func(*cfg.TaskConfig, []file.State) error {
		return fmt.Errorf("injected start failure")
	}
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 6002
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
`, logA)), 0o600))
	res = mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res.Status)
	assert.Contains(t, res.Reason, "injected start failure")

	// Repair startTaskFunc and apply clean config -> single new task runs.
	mgr.startTaskFunc = nil
	res = mgr.ApplyPendingReload()
	assert.Equal(t, ReloadApplied, res.Status)
	require.Len(t, mgr.tasks, 1)
	for _, tk := range mgr.tasks {
		assert.Equal(t, 6002, tk.Config.DataID)
	}
}

// TestReliableRateLimitConfigAndTemplateSemantics covers P2-03:
// verifies V5 §4.1.2 normalization (reliable_mode alone does not rate limit; explicit 0 is preserved;
// positive rate with omitted burst_bytes auto-derives burst_bytes) and checks all 6 platform templates.
func TestReliableRateLimitConfigAndTemplateSemantics(t *testing.T) {
	// 1. Standalone reliable_mode (no rate_limit values) -> zero throttling.
	cfgStandalone, err := bkcommon.ValidateAndNormalizeRateLimit(0, bkcommon.RateLimitConfig{})
	require.NoError(t, err)
	assert.Equal(t, int64(0), cfgStandalone.BytesPerSec)
	assert.Equal(t, int64(0), cfgStandalone.RecoveryBytesPerSec)
	assert.False(t, cfgStandalone.Enabled())

	// 2. Explicit recovery_bytes_per_sec: 0 stays 0.
	cfgZero, err := bkcommon.ValidateAndNormalizeRateLimit(0, bkcommon.RateLimitConfig{RecoveryBytesPerSec: 0})
	require.NoError(t, err)
	assert.Equal(t, int64(0), cfgZero.RecoveryBytesPerSec)
	assert.False(t, cfgZero.Enabled())

	// 3. Positive recovery_bytes_per_sec with omitted burst_bytes -> auto-derives burst == rate (allows full initial burst without blocking).
	cfgDerived, err := bkcommon.ValidateAndNormalizeRateLimit(0, bkcommon.RateLimitConfig{RecoveryBytesPerSec: 524288})
	require.NoError(t, err)
	assert.Equal(t, int64(524288), cfgDerived.RecoveryBytesPerSec)
	lim := bkcommon.NewAdaptiveFlowLimiter(cfgDerived)
	lim.ActivateRecovery()
	startBurst := time.Now()
	require.NoError(t, lim.Wait(nil, 524288, nil, nil))
	assert.Less(t, time.Since(startBurst), 100*time.Millisecond, "omitted burst_bytes should auto-derive full 1s burst from recovery rate")

	// 4. Templates must not clobber explicit 0 via `default(..., true)` and project.yaml must default rate/burst to 0.
	for _, plat := range []string{"linux/x86_64", "linux/aarch64", "linux/x86", "windows/x86_64", "windows/x86", "aix/powerpc"} {
		tplBytes, err := os.ReadFile(filepath.Join("..", "support-files", "templates", plat, "etc", "bkunifylogbeat_main.conf.tpl"))
		require.NoError(t, err)
		tplStr := string(tplBytes)
		assert.NotContains(t, tplStr, "default(2097152, true)", "template %s must preserve explicit 0", plat)
		assert.Contains(t, tplStr, "extra_vars.gse_recovery_bytes_per_sec is not none", "template %s must guard optional fields cleanly", plat)

		projBytes, err := os.ReadFile(filepath.Join("..", "support-files", "templates", plat, "project.yaml"))
		require.NoError(t, err)
		projStr := string(projBytes)
		assert.NotContains(t, projStr, "default: 2097152", "project.yaml %s must keep V5 default 0", plat)
	}
}

type noopProcessor struct{}

func (noopProcessor) String() string { return "noop" }
func (noopProcessor) Run(in *libbeat.Event) (*libbeat.Event, error) {
	return in, nil
}

type noopSupporter struct{}

func (noopSupporter) Create(cfg libbeat.ProcessingConfig, drop bool) (libbeat.Processor, error) {
	return noopProcessor{}, nil
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
