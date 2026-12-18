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
	"github.com/TencentBlueKing/bkunifylogbeat/task/input"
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
	restoreReliable := outputgse.SetActiveReliableForTest(true)
	defer restoreReliable()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "app.log")
	payload := make([]byte, 500)
	require.NoError(t, os.WriteFile(logPath, payload, 0o600))
	info, err := os.Stat(logPath)
	require.NoError(t, err)
	realState := file.NewState(info, logPath, "log", nil, file.IdentifierInode)
	realState.Offset = 10
	realState.Finished = true

	prevReg := Registrar
	defer func() { Registrar = prevReg }()

	// Registrar == nil -> unknown
	Registrar = nil
	checker := NewBacklogChecker(100, nil, nil, func() (int64, bool) { return 0, true })
	hasBacklog, known := checker()
	assert.False(t, known)
	assert.False(t, hasBacklog)

	// Active files not ready -> unknown
	checker = NewBacklogChecker(100, func() ([]ActiveMatchedFile, bool) { return nil, false }, func() []file.State { return nil }, func() (int64, bool) { return 0, true })
	hasBacklog, known = checker()
	assert.False(t, known)
	assert.False(t, hasBacklog)

	// Queue metric unknown -> unknown
	checker = NewBacklogChecker(100, nil, func() []file.State { return nil }, nil)
	hasBacklog, known = checker()
	assert.False(t, known)
	assert.False(t, hasBacklog)

	newLimiter := func(c bkcommon.BacklogChecker) *bkcommon.AdaptiveFlowLimiter {
		lim := bkcommon.NewAdaptiveFlowLimiter(bkcommon.RateLimitConfig{
			RecoveryBytesPerSec:           1024,
			BurstBytes:                    512,
			RecoveryExitIdleWindow:        30 * time.Second,
			RecoveryBacklogThresholdBytes: 100,
			RecoveryMaxDuration:           10 * time.Minute,
		})
		lim.SetBacklogChecker(c)
		lim.MaybeActivateColdStart()
		return lim
	}

	// Scenario 1: Same inode, confirmed offset=10, Finished=true -> known=true, hasBacklog=true, limiter activates.
	checker = NewBacklogChecker(
		100,
		func() ([]ActiveMatchedFile, bool) {
			return []ActiveMatchedFile{{Path: logPath, TailFiles: false, StartModeKnown: true}}, true
		},
		func() []file.State { return []file.State{realState} },
		func() (int64, bool) { return 1, true },
	)
	hasBacklog, known = checker()
	assert.True(t, known)
	assert.True(t, hasBacklog)
	lim1 := newLimiter(checker)
	assert.True(t, lim1.IsRecoveryActive(), "same inode Finished=true backlog must activate cold-start recovery")

	// Scenario 2: Same path rotated to brand-new inode; old state had Offset > fileSize on same Source -> must NOT reuse old offset.
	oldRotatedState := realState
	// Create the replacement file while the old file still exists so the filesystem
	// cannot immediately recycle the removed inode (observed on Linux CI runners).
	rotatedTmpPath := logPath + ".rotated"
	require.NoError(t, os.WriteFile(rotatedTmpPath, payload, 0o600))
	rotatedInfo, err := os.Stat(rotatedTmpPath)
	require.NoError(t, err)
	rotatedDiskState := file.NewState(rotatedInfo, rotatedTmpPath, "log", nil, file.IdentifierInode)
	require.False(t, rotatedDiskState.FileStateOS.IsSame(realState.FileStateOS), "test precondition: replacement file must have a distinct inode")
	require.NoError(t, os.Remove(logPath))
	require.NoError(t, os.Rename(rotatedTmpPath, logPath))
	oldRotatedState.Offset = 5000 // > 500 bytes of new file; stale inode must be ignored
	checker = NewBacklogChecker(
		100,
		func() ([]ActiveMatchedFile, bool) {
			return []ActiveMatchedFile{{Path: logPath, TailFiles: false, StartModeKnown: true}}, true
		},
		func() []file.State { return []file.State{oldRotatedState} },
		func() (int64, bool) { return 1, true },
	)
	hasBacklog, known = checker()
	assert.True(t, known)
	assert.True(t, hasBacklog, "rotated new inode with tail_files=false must count full file size instead of reusing old inode offset")
	assert.True(t, newLimiter(checker).IsRecoveryActive())

	// Scenario 3: No historical state, tail_files=false -> counts full size -> backlog true, limiter activates (T06/T18).
	checker = NewBacklogChecker(
		100,
		func() ([]ActiveMatchedFile, bool) {
			return []ActiveMatchedFile{{Path: logPath, TailFiles: false, StartModeKnown: true}}, true
		},
		func() []file.State { return nil },
		func() (int64, bool) { return 1, true },
	)
	hasBacklog, known = checker()
	assert.True(t, known)
	assert.True(t, hasBacklog)
	limUnseenFromStart := newLimiter(checker)
	assert.True(t, limUnseenFromStart.IsRecoveryActive())
	// With burst=512 & rate=1024 B/s, charging burst then a 256-byte batch must be rate-limited even with queueActive=1.
	require.NoError(t, limUnseenFromStart.Wait(nil, 512, nil, nil))
	waitStart := time.Now()
	require.NoError(t, limUnseenFromStart.Wait(nil, 256, nil, nil))
	assert.GreaterOrEqual(t, time.Since(waitStart), 150*time.Millisecond, "T06/T18 initial batch must be rate-limited under shallow queue when unseen backlog > threshold")

	// Scenario 4 (control group): No historical state, tail_files=true -> starts at EOF -> backlog false, limiter inactive.
	checker = NewBacklogChecker(
		100,
		func() ([]ActiveMatchedFile, bool) {
			return []ActiveMatchedFile{{Path: logPath, TailFiles: true, StartModeKnown: true}}, true
		},
		func() []file.State { return nil },
		func() (int64, bool) { return 1, true },
	)
	hasBacklog, known = checker()
	assert.True(t, known)
	assert.False(t, hasBacklog)
	assert.False(t, newLimiter(checker).IsRecoveryActive())

	// Scenario 5: Recursive glob **/*.log matching two nested subdirectories via real Manager + Registrar protection (P1-04 & T13).
	recBase := filepath.Join(dir, "rec")
	nestedDir := filepath.Join(recBase, "sub1", "sub2")
	require.NoError(t, os.MkdirAll(nestedDir, 0o755))
	deepLog := filepath.Join(nestedDir, "deep.log")
	require.NoError(t, os.WriteFile(deepLog, make([]byte, 500), 0o600))
	deepInfo, err := os.Stat(deepLog)
	require.NoError(t, err)
	deepState := file.NewState(deepInfo, deepLog, "log", nil, file.IdentifierInode)
	deepState.Offset = 20
	deepState.Finished = true
	deepState.Id = deepState.ID()

	recConfDir := filepath.Join(dir, "rec-conf")
	require.NoError(t, os.MkdirAll(recConfDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(recConfDir, "rec.conf"), []byte(fmt.Sprintf(`local:
  - dataid: 6101
    paths:
      - %s
    tail_files: false
`, filepath.Join(recBase, "**", "*.log"))), 0o600))
	recBeatDone := make(chan struct{})
	defer close(recBeatDone)
	recMgr, err := NewManager(cfg.Config{
		FileIdentifier: "inode",
		SecConfigs:     []cfg.SecConfigItem{{Path: recConfDir, Pattern: "*.conf"}},
	}, recBeatDone)
	require.NoError(t, err)
	require.NoError(t, recMgr.Start())
	defer recMgr.Stop()

	matchedRec, readyRec := recMgr.ActiveMatchedFiles()
	require.True(t, readyRec)
	require.Len(t, matchedRec, 1, "Manager.ActiveMatchedFiles must expand recursive **/*.log globs like Beats")
	assert.Equal(t, filepath.Clean(deepLog), matchedRec[0].Path)

	protectedRec, readyProt := recMgr.ProtectedStateIDs()
	require.True(t, readyProt)
	_, hasDeepProt := protectedRec[deepState.ID()]
	assert.True(t, hasDeepProt, "T13: Manager.ProtectedStateIDs must include nested recursive **/*.log files")

	recChecker := NewBacklogChecker(
		100,
		recMgr.ActiveMatchedFiles,
		func() []file.State { return []file.State{deepState} },
		func() (int64, bool) { return 1, true },
	)
	hasBacklog, known = recChecker()
	assert.True(t, known)
	assert.True(t, hasBacklog)
	assert.True(t, newLimiter(recChecker).IsRecoveryActive())

	// Scenario 6: Unknown start mode (StartModeKnown=false) without historical state -> conservative unknown -> limiter activates (T06/T18).
	checker = NewBacklogChecker(
		100,
		func() ([]ActiveMatchedFile, bool) {
			return []ActiveMatchedFile{{Path: logPath, StartModeKnown: false}}, true
		},
		func() []file.State { return nil },
		func() (int64, bool) { return 1, true },
	)
	hasBacklog, known = checker()
	assert.False(t, known)
	assert.False(t, hasBacklog)
	limUnknown := newLimiter(checker)
	assert.True(t, limUnknown.IsRecoveryActive(), "unknown start mode on unseen file must conservatively activate recovery throttling")
	require.NoError(t, limUnknown.Wait(nil, 512, nil, nil))
	unknownWaitStart := time.Now()
	require.NoError(t, limUnknown.Wait(nil, 256, nil, nil))
	assert.GreaterOrEqual(t, time.Since(unknownWaitStart), 150*time.Millisecond)

	// Verify T13 recursive file state survives Registrar GC cycles with original offset preserved.
	storage.InitMemory()
	deepExpired := deepState
	deepExpired.TTL = 1 * time.Second
	expiredAt := time.Now().Add(-time.Minute)
	deepExpired.GraceUntil = &expiredAt
	require.NoError(t, storage.Set("localtime", time.Now().Format(time.UnixDate), 0))
	rawDeep, err := json.Marshal(deepExpired)
	require.NoError(t, err)
	require.NoError(t, storage.Set("state:"+deepExpired.ID(), string(rawDeep), 0))
	recReg, err := registrar.New(cfg.Registry{FlushTimeout: 5 * time.Millisecond, GcFrequency: 2 * time.Millisecond, StateGrace: time.Second}, "inode")
	require.NoError(t, err)
	recReg.SetProtectedStateChecker(recMgr.ProtectedStateIDs)
	require.NoError(t, recReg.Start())
	time.Sleep(25 * time.Millisecond)
	recReg.Stop()
	storage.Close()
	var preservedDeep file.State
	for _, s := range recReg.GetStates() {
		if s.ID() == deepState.ID() {
			preservedDeep = s
		}
	}
	assert.Equal(t, int64(20), preservedDeep.Offset, "T13: recursive nested file state must survive GC with offset=20")

	// Non-ErrNotExist stat error (ENOTDIR) -> conservative unknown
	notDirFile := filepath.Join(dir, "regular-file")
	require.NoError(t, os.WriteFile(notDirFile, []byte("x"), 0o600))
	checker = NewBacklogChecker(
		100,
		func() ([]ActiveMatchedFile, bool) {
			return []ActiveMatchedFile{{Path: filepath.Join(notDirFile, "child.log"), StartModeKnown: true}}, true
		},
		func() []file.State { return []file.State{realState} },
		func() (int64, bool) { return 0, true },
	)
	hasBacklog, known = checker()
	assert.False(t, known)
	assert.False(t, hasBacklog)

	// Disk unread <= threshold but queue active > 64 -> backlog true
	realState.Offset = 480
	checker = NewBacklogChecker(100, nil, func() []file.State { return []file.State{realState} }, func() (int64, bool) { return 65, true })
	hasBacklog, known = checker()
	assert.True(t, known)
	assert.True(t, hasBacklog)

	// Both low -> backlog false, known true
	checker = NewBacklogChecker(100, nil, func() []file.State { return []file.State{realState} }, func() (int64, bool) { return 10, true })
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

	// Same fixed directory with mutually exclusive filename prefixes must NOT be rejected.
	tAccessGlob := makeTestTaskConfig(t, 1007, []string{filepath.Join(payDir, "access*.log")}, nil)
	tErrorGlob := makeTestTaskConfig(t, 1008, []string{filepath.Join(payDir, "error*.log")}, nil)
	require.NoError(t, validateReliableTasks(cfg.Config{FileIdentifier: "inode"}, map[string]*cfg.TaskConfig{
		tAccessGlob.ID: tAccessGlob,
		tErrorGlob.ID:  tErrorGlob,
	}))

	// Prefix-related basename globs remain conservatively treated as overlapping.
	tAccessErrGlob := makeTestTaskConfig(t, 1009, []string{filepath.Join(payDir, "access-error*.log")}, nil)
	err = validateReliableTasks(cfg.Config{FileIdentifier: "inode"}, map[string]*cfg.TaskConfig{
		tAccessGlob.ID:    tAccessGlob,
		tAccessErrGlob.ID: tAccessErrGlob,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlapping")

	// access*.log vs *.log (empty prefix before wildcard) must still be identified as overlapping.
	tAllLogGlob := makeTestTaskConfig(t, 1010, []string{filepath.Join(payDir, "*.log")}, nil)
	err = validateReliableTasks(cfg.Config{FileIdentifier: "inode"}, map[string]*cfg.TaskConfig{
		tAccessGlob.ID: tAccessGlob,
		tAllLogGlob.ID: tAllLogGlob,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlapping")
}

// TestReliableSameDirDisjointGlobsStartAndCollect covers PR #157 review comment:
// two independent tasks matching access*.log and error*.log in the same directory must both
// start and collect their respective new logs, while access*.log + *.log still fails validation.
func TestReliableSameDirDisjointGlobsStartAndCollect(t *testing.T) {
	t.Cleanup(outputgse.SetActiveReliableForTest(true))
	t.Cleanup(input.ResetFileOwnershipForTest)
	t.Cleanup(input.SetStatePublisherForTest(func(beat.Event) {}))

	confDir := t.TempDir()
	logDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(confDir, "access.conf"), []byte(fmt.Sprintf(`local:
  - dataid: 6901
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
    backoff: 50ms
    max_backoff: 100ms
    package_count: 1
`, filepath.Join(logDir, "access*.log"))), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(confDir, "error.conf"), []byte(fmt.Sprintf(`local:
  - dataid: 6902
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
    backoff: 50ms
    max_backoff: 100ms
    package_count: 1
`, filepath.Join(logDir, "error*.log"))), 0o600))

	var capMu sync.Mutex
	captured := make(map[int][]string)
	t.Cleanup(task.SetEventPublisherForTest(func(ev beat.Event) bool {
		if ev.Fields == nil {
			return true
		}
		dataID := 0
		if v, ok := ev.Fields["dataid"]; ok {
			switch n := v.(type) {
			case int:
				dataID = n
			case int64:
				dataID = int(n)
			}
		}
		capMu.Lock()
		captured[dataID] = append(captured[dataID], fmt.Sprint(ev.Fields))
		capMu.Unlock()
		return true
	}))

	mainCfg := cfg.Config{
		FileIdentifier: "inode",
		SecConfigs:     []cfg.SecConfigItem{{Path: confDir, Pattern: "*.conf"}},
	}
	beatDone := make(chan struct{})
	mgr, err := NewManager(mainCfg, beatDone)
	require.NoError(t, err)
	require.NoError(t, mgr.Start())
	t.Cleanup(func() {
		_ = mgr.Stop()
		close(beatDone)
	})
	require.Len(t, mgr.tasks, 2, "both access*.log and error*.log tasks must start in reliable mode")

	require.NoError(t, os.WriteFile(filepath.Join(logDir, "access-20261218.log"), []byte("access-hit-1\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(logDir, "error-20261218.log"), []byte("error-hit-1\n"), 0o600))

	require.Eventually(t, func() bool {
		capMu.Lock()
		defer capMu.Unlock()
		var gotAccess, gotError bool
		for _, body := range captured[6901] {
			if strings.Contains(body, "access-hit-1") {
				gotAccess = true
			}
		}
		for _, body := range captured[6902] {
			if strings.Contains(body, "error-hit-1") {
				gotError = true
			}
		}
		return gotAccess && gotError
	}, 10*time.Second, 20*time.Millisecond, "both access*.log and error*.log tasks must collect their respective logs")

	capMu.Lock()
	for _, body := range captured[6901] {
		assert.NotContains(t, body, "error-hit-1", "access task must not collect error*.log")
	}
	for _, body := range captured[6902] {
		assert.NotContains(t, body, "access-hit-1", "error task must not collect access*.log")
	}
	capMu.Unlock()

	// Negative case: access*.log + *.log in the same directory must still be rejected.
	badConfDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(badConfDir, "access.conf"), []byte(fmt.Sprintf(`local:
  - dataid: 6903
    paths:
      - %s
`, filepath.Join(logDir, "access*.log"))), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(badConfDir, "all.conf"), []byte(fmt.Sprintf(`local:
  - dataid: 6904
    paths:
      - %s
`, filepath.Join(logDir, "*.log"))), 0o600))
	badMgr, err := NewManager(cfg.Config{
		FileIdentifier: "inode",
		SecConfigs:     []cfg.SecConfigItem{{Path: badConfDir, Pattern: "*.conf"}},
	}, beatDone)
	require.NoError(t, err)
	err = badMgr.Start()
	require.Error(t, err, "access*.log and *.log in the same directory must be rejected as overlapping")
	assert.Contains(t, err.Error(), "overlapping")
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
		"endpoint":           sockPath,
		"hostip":             "127.0.0.1",
		"cloudid":            0,
		"reliable_mode":      true,
		"startup_wait_agent": true,
		"dialtimeout":        "500ms",
		"retrymaxinterval":   "200ms",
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
		env := make([]string, 0, len(os.Environ())+2)
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "GLIBC_TUNABLES=") {
				env = append(env, entry)
			}
		}
		// GitHub Actions Ubuntu runners can reject the rseq syscall for freshly
		// execed child processes under their seccomp profile, causing glibc 2.35+
		// to abort with "Fatal glibc error: rseq registration failed". Disable
		// glibc rseq registration for the helper subprocess only.
		tunables := "glibc.pthread.rseq=0"
		if prev := os.Getenv("GLIBC_TUNABLES"); prev != "" && !strings.Contains(prev, "glibc.pthread.rseq=") {
			tunables = prev + ":glibc.pthread.rseq=0"
		}
		env = append(env, "GLIBC_TUNABLES="+tunables, "BKUNIFYLOGBEAT_KILL9_HELPER=1")
		cmd.Env = env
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

// TestReliableReloadInvalidRegexPreservesOldTask covers P1-02 (T19):
// invalid exclude_lines regex and Beats Input validation failures (max_bytes: 0) must be rejected
// BEFORE stopping the old task; runtime new-task start failures must roll back via explicit association
// and report any rollback failure cleanly. The surviving task must keep collecting newly appended lines
// without requiring another reload, and repaired config must leave a single同源 task running.
func TestReliableReloadInvalidRegexPreservesOldTask(t *testing.T) {
	restoreReliable := outputgse.SetActiveReliableForTest(true)
	defer restoreReliable()

	type capturedEvent struct {
		dataID int
		body   string
	}
	var capMu sync.Mutex
	var captured []capturedEvent
	var totalPubEvents atomic.Int64
	restorePub := task.SetEventPublisherForTest(func(ev libbeat.Event) bool {
		totalPubEvents.Add(1)
		if ev.Fields == nil {
			return true
		}
		var dataID int
		if v, ok := ev.Fields["dataid"]; ok {
			switch n := v.(type) {
			case int:
				dataID = n
			case int64:
				dataID = int(n)
			}
		}
		capMu.Lock()
		captured = append(captured, capturedEvent{dataID: dataID, body: fmt.Sprint(ev.Fields)})
		capMu.Unlock()
		return true
	})
	defer restorePub()

	waitCollected := func(wantDataID int, substr string) {
		t.Helper()
		ok := assert.Eventually(t, func() bool {
			capMu.Lock()
			defer capMu.Unlock()
			for _, ev := range captured {
				if ev.dataID == wantDataID && strings.Contains(ev.body, substr) {
					return true
				}
			}
			return false
		}, 10*time.Second, 20*time.Millisecond)
		if !ok {
			capMu.Lock()
			snapshot := append([]capturedEvent(nil), captured...)
			capMu.Unlock()
			t.Fatalf("expected event dataid=%d containing %q (totalPub=%d, captured=%+v)", wantDataID, substr, totalPubEvents.Load(), snapshot)
		}
	}

	appendLine := func(path, line string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		require.NoError(t, err)
		_, err = fmt.Fprintln(f, line)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	confDir := t.TempDir()
	logDir := t.TempDir()
	logA := filepath.Join(logDir, "regex.log")
	appendLine(logA, "seq-init-001")

	confA := filepath.Join(confDir, "a.conf")
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 6001
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
    backoff: 50ms
    max_backoff: 200ms
    package_count: 1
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
	waitCollected(6001, "seq-init-001")

	// Case A: Invalid regexp exclude_lines: ['['] -> rejected at precheck before stopping origTask.
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 6001
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
    backoff: 50ms
    max_backoff: 200ms
    package_count: 1
    exclude_lines: ['[']
`, logA)), 0o600))

	res := mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res.Status)
	assert.Contains(t, res.Reason, "error parsing")
	require.Len(t, mgr.tasks, 1, "old task must remain running after regex precheck failure")
	assert.Same(t, origTask, mgr.tasks[origTask.Config.ID])

	// Case B: Beats real Input validation failure max_bytes: 0 -> rejected BEFORE stopping origTask,
	// and newly appended sequenced lines are collected without another reload.
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 6001
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
    backoff: 50ms
    max_backoff: 200ms
    package_count: 1
    max_bytes: 0
`, logA)), 0o600))

	res = mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res.Status)
	assert.Contains(t, res.Reason, "max_bytes")
	require.Len(t, mgr.tasks, 1, "old task must remain running after max_bytes=0 precheck failure")
	assert.Same(t, origTask, mgr.tasks[origTask.Config.ID])
	appendLine(logA, "seq-after-maxbytes0-002")
	waitCollected(6001, "seq-after-maxbytes0-002")

	// Case C: Injected start failure ONLY on new config (dataid 6002, new hashed Task ID) ->
	// explicit old-to-new mapping must roll back 6001, return ReloadRejected, and continue collecting immediately.
	mgr.startTaskFunc = func(tc *cfg.TaskConfig, states []file.State) error {
		if tc != nil && tc.DataID == 6002 {
			return fmt.Errorf("injected start failure for 6002")
		}
		return mgr.startTask(tc, states)
	}
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 6002
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
    backoff: 50ms
    max_backoff: 200ms
    package_count: 1
`, logA)), 0o600))
	res = mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res.Status)
	assert.Contains(t, res.Reason, "injected start failure for 6002")
	mgr.tasksMu.RLock()
	require.Len(t, mgr.tasks, 1, "rolled-back old task must remain active after new config start failure")
	for _, tk := range mgr.tasks {
		assert.Equal(t, 6001, tk.Config.DataID)
	}
	mgr.tasksMu.RUnlock()
	appendLine(logA, "seq-after-rollback-003")
	waitCollected(6001, "seq-after-rollback-003")

	// Case D: Verify rollback failure itself is explicitly reported in Reason.
	mgr.startTaskFunc = func(tc *cfg.TaskConfig, states []file.State) error {
		if tc != nil && tc.DataID == 6002 {
			return fmt.Errorf("injected start failure for 6002")
		}
		return fmt.Errorf("injected rollback failure for 6001")
	}
	res = mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res.Status)
	assert.Contains(t, res.Reason, "injected start failure for 6002")
	assert.Contains(t, res.Reason, "rollback")
	assert.Contains(t, res.Reason, "injected rollback failure for 6001")

	// Case E: Clear failure injection -> repaired config applies cleanly with a single同源 task (6002).
	mgr.startTaskFunc = nil
	res = mgr.ApplyPendingReload()
	assert.Equal(t, ReloadApplied, res.Status)
	mgr.tasksMu.RLock()
	require.Len(t, mgr.tasks, 1)
	for _, tk := range mgr.tasks {
		assert.Equal(t, 6002, tk.Config.DataID)
	}
	mgr.tasksMu.RUnlock()
	appendLine(logA, "seq-after-repair-004")
	waitCollected(6002, "seq-after-repair-004")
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

	// 4. Templates/project.yaml must keep lean reliable mode switch with 10 MiB/s recovery rate limit.
	// Enabled template config: reliable_mode=true + rate_limit.recovery_bytes_per_sec=10485760.
	enabledCfg := &outputgse.Config{
		ReliableMode: true,
		RateLimit:    bkcommon.RateLimitConfig{RecoveryBytesPerSec: 10485760},
	}
	require.NoError(t, enabledCfg.Validate())
	normEnabled, err := bkcommon.ValidateAndNormalizeRateLimit(0, enabledCfg.RateLimit)
	require.NoError(t, err)
	assert.Equal(t, int64(10485760), normEnabled.RecoveryBytesPerSec)
	assert.Equal(t, int64(0), normEnabled.BytesPerSec)
	assert.Equal(t, int64(0), normEnabled.BurstBytes, "omitted burst_bytes uses libgse auto-derivation")
	assert.Equal(t, 30*time.Second, normEnabled.RecoveryExitIdleWindow)
	assert.Equal(t, int64(10*1024*1024), normEnabled.RecoveryBacklogThresholdBytes)
	assert.Equal(t, 10*time.Minute, normEnabled.RecoveryMaxDuration)
	assert.True(t, normEnabled.Enabled())

	// Disabled template config omits rate_limit entirely and stays valid.
	disabledCfg := &outputgse.Config{ReliableMode: false}
	require.NoError(t, disabledCfg.Validate())
	// Residual non-zero rate_limit with reliable_mode=false must be rejected.
	require.Error(t, (&outputgse.Config{
		ReliableMode: false,
		RateLimit:    bkcommon.RateLimitConfig{RecoveryBytesPerSec: 10485760},
	}).Validate())

	removedProjectVars := []string{
		"gse_startup_wait_agent",
		"gse_retrymaxinterval",
		"gse_dialtimeout",
		"gse_bytes_per_sec",
		"gse_recovery_bytes_per_sec",
		"gse_burst_bytes",
		"gse_qps",
		"gse_recovery_exit_idle_window",
		"gse_recovery_backlog_threshold_bytes",
		"gse_recovery_max_duration",
	}
	for _, plat := range []string{"linux/x86_64", "linux/aarch64", "linux/x86", "windows/x86_64", "windows/x86", "aix/powerpc"} {
		tplBytes, err := os.ReadFile(filepath.Join("..", "support-files", "templates", plat, "etc", "bkunifylogbeat_main.conf.tpl"))
		require.NoError(t, err)
		tplStr := string(tplBytes)
		assert.NotContains(t, tplStr, "default(2097152, true)", "template %s must not retain old default override", plat)
		assert.Contains(t, tplStr, `(extra_vars.gse_reliable_mode | default(false) | lower) == "true"`, "template %s must use simplified reliable_mode switch", plat)
		assert.Contains(t, tplStr, "  reliable_mode: true\n  rate_limit:\n    recovery_bytes_per_sec: 10485760", "template %s must enable 10 MiB/s recovery rate limit when reliable_mode=true", plat)
		assert.Contains(t, tplStr, "{%- else %}\n  reliable_mode: false\n{%- endif %}", "template %s must omit rate_limit when reliable_mode is disabled/default", plat)
		ifIdx := strings.Index(tplStr, `(extra_vars.gse_reliable_mode | default(false) | lower) == "true"`)
		elseIdx := strings.Index(tplStr[ifIdx:], "{%- else %}")
		assert.Greater(t, elseIdx, 0)
		trueBranch := tplStr[ifIdx : ifIdx+elseIdx]
		assert.Contains(t, trueBranch, "rate_limit:")
		assert.NotContains(t, tplStr, "gse_bytes_per_sec", "template %s must not keep removed optional rate fields", plat)
		assert.NotContains(t, tplStr, "gse_startup_wait_agent", "template %s must not keep removed startup_wait_agent field", plat)

		projBytes, err := os.ReadFile(filepath.Join("..", "support-files", "templates", plat, "project.yaml"))
		require.NoError(t, err)
		projStr := string(projBytes)
		assert.NotContains(t, projStr, "default: 2097152", "project.yaml %s must keep V5 default 0", plat)
		assert.Contains(t, projStr, "gse_reliable_mode:", "project.yaml %s must expose gse_reliable_mode", plat)
		assert.Contains(t, projStr, "修改需重启生效", "project.yaml %s must preserve restart note", plat)
		for _, removed := range removedProjectVars {
			assert.NotContains(t, projStr, removed+":", "project.yaml %s must not expose removed variable %s", plat, removed)
		}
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

// TestReliableStartupConcurrentRegistrarGCAndProtection covers P1-03 (T12/T13):
// concurrent Registrar 1ms GC / 2ms flush during slow Manager.Start must have zero races,
// defer state eviction while keeping ACK flushing active, preserve protected states across reopen,
// and reclaim expired states once protection is released.
func TestReliableStartupConcurrentRegistrarGCAndProtection(t *testing.T) {
	restoreReliable := outputgse.SetActiveReliableForTest(true)
	defer restoreReliable()

	runScenario := func(t *testing.T, useBoltDB bool) {
		t.Helper()
		dir := t.TempDir()
		confDir := filepath.Join(dir, "conf.d")
		logDir := filepath.Join(dir, "logs")
		require.NoError(t, os.MkdirAll(confDir, 0o755))
		require.NoError(t, os.MkdirAll(logDir, 0o755))

		protectedLog := filepath.Join(logDir, "protected.log")
		unrelatedLog := filepath.Join(logDir, "unrelated.log")
		require.NoError(t, os.WriteFile(protectedLog, []byte("p\n"), 0o600))
		require.NoError(t, os.WriteFile(unrelatedLog, []byte("u\n"), 0o600))

		protInfo, err := os.Stat(protectedLog)
		require.NoError(t, err)
		unrelatedInfo, err := os.Stat(unrelatedLog)
		require.NoError(t, err)

		expiredGrace := time.Now().Add(-time.Minute)
		protState := file.NewState(protInfo, protectedLog, "log", nil, file.IdentifierInode)
		protState.Offset = 123
		protState.Finished = true
		protState.TTL = time.Second
		protState.GraceUntil = &expiredGrace
		protState.Id = protState.ID()

		unrelatedState := file.NewState(unrelatedInfo, unrelatedLog, "log", nil, file.IdentifierInode)
		unrelatedState.Offset = 45
		unrelatedState.Finished = true
		unrelatedState.TTL = time.Second
		unrelatedState.GraceUntil = &expiredGrace
		unrelatedState.Id = unrelatedState.ID()

		confA := filepath.Join(confDir, "a.conf")
		require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 6201
    paths:
      - %s
    tail_files: false
    scan_frequency: 50ms
`, protectedLog)), 0o600))

		prevReg := Registrar
		defer func() { Registrar = prevReg }()

		dbPath := filepath.Join(dir, "registrar.db")
		initStore := func() {
			if useBoltDB {
				require.NoError(t, storage.Init(dbPath, nil))
			} else {
				storage.InitMemory()
			}
		}
		initStore()
		defer func() { _ = storage.CloseWithError() }()

		require.NoError(t, storage.Set("localtime", time.Now().Format(time.UnixDate), 0))
		for _, st := range []file.State{protState, unrelatedState} {
			raw, mErr := json.Marshal(st)
			require.NoError(t, mErr)
			require.NoError(t, storage.Set("state:"+st.ID(), string(raw), 0))
		}

		reg, err := registrar.New(cfg.Registry{
			FlushTimeout: 2 * time.Millisecond,
			GcFrequency:  time.Millisecond,
			StateGrace:   time.Second,
		}, file.IdentifierInode)
		require.NoError(t, err)
		Registrar = reg

		mainCfg := cfg.Config{
			FileIdentifier: file.IdentifierInode,
			SecConfigs:     []cfg.SecConfigItem{{Path: confDir, Pattern: "*.conf"}},
		}
		beatDone := make(chan struct{})
		defer close(beatDone)
		mgr, err := NewManager(mainCfg, beatDone)
		require.NoError(t, err)
		defer mgr.Stop()

		ackDuringStartup := protState
		ackDuringStartup.Offset = 222
		ackDuringStartup.Finished = false
		ackDuringStartup.TTL = -1
		ackDuringStartup.GraceUntil = nil

		var midStartupCheckDone atomic.Bool
		mgr.startTaskFunc = func(tc *cfg.TaskConfig, states []file.State) error {
			// Span multiple 1ms GC & 2ms flush ticks while Manager writes m.tasks concurrently.
			time.Sleep(25 * time.Millisecond)
			if midStartupCheckDone.CompareAndSwap(false, true) {
				// While Manager.started is still false, GC must defer even for unrelated expired states.
				var protMid, unrelatedMid bool
				for _, s := range reg.GetStates() {
					switch s.ID() {
					case protState.ID():
						protMid = true
					case unrelatedState.ID():
						unrelatedMid = true
					}
				}
				assert.True(t, protMid, "protected state must remain untouched during deferred startup GC")
				assert.True(t, unrelatedMid, "GC must defer while Manager.Start is still initializing")
			}
			return mgr.startTask(tc, states)
		}

		// Register checker before Registrar.Start just like LogBeat.Run.
		reg.SetProtectedStateChecker(mgr.ProtectedStateIDs)
		require.NoError(t, reg.Start())

		// Verify ACKs continue to be consumed and persisted even while startup GC is deferred.
		reg.Channel <- []file.State{ackDuringStartup}
		require.NoError(t, mgr.Start())

		// Wait past startup for several GC + flush cycles after Manager.started becomes true.
		require.Eventually(t, func() bool {
			var protFound, unrelatedFound bool
			for _, st := range reg.GetStates() {
				switch st.ID() {
				case protState.ID():
					if st.Offset == 222 {
						protFound = true
					}
				case unrelatedState.ID():
					unrelatedFound = true
				}
			}
			return protFound && !unrelatedFound
		}, 3*time.Second, 10*time.Millisecond, "protected state must keep startup ACK and unrelated expired state must be reclaimed after startup")

		if useBoltDB {
			reg.Stop()
			require.NoError(t, storage.CloseWithError())

			// Reopen BoltDB to verify persisted integrity.
			require.NoError(t, storage.Init(dbPath, nil))
			reopenReg, err := registrar.New(cfg.Registry{
				FlushTimeout: 2 * time.Millisecond,
				GcFrequency:  time.Millisecond,
				StateGrace:   time.Second,
			}, file.IdentifierInode)
			require.NoError(t, err)
			Registrar = reopenReg
			var reopenedOffset int64 = -1
			for _, s := range reopenReg.GetStates() {
				if s.ID() == protState.ID() {
					reopenedOffset = s.Offset
				}
			}
			assert.Equal(t, int64(222), reopenedOffset, "reopened BoltDB must retain protected offset=222")
			_, unrelatedErr := storage.Get("state:" + unrelatedState.ID())
			assert.Equal(t, storage.ErrNotFound, unrelatedErr, "unprotected expired state must be absent from BoltDB")

			// Release protection via reload removing confA, then verify expired protected state is reclaimed.
			reopenReg.SetProtectedStateChecker(mgr.ProtectedStateIDs)
			require.NoError(t, reopenReg.Start())
			defer reopenReg.Stop()

			protExpired := ackDuringStartup
			protExpired.Finished = true
			protExpired.TTL = time.Second
			protExpired.GraceUntil = &expiredGrace
			reopenReg.MetadataChannel <- []file.State{protExpired}
			time.Sleep(15 * time.Millisecond)

			require.NoError(t, os.Remove(confA))
			res := mgr.ReloadWithSource(mainCfg, "sigusr1")
			assert.Equal(t, ReloadApplied, res.Status)

			require.Eventually(t, func() bool {
				_, getErr := storage.Get("state:" + protState.ID())
				return getErr == storage.ErrNotFound
			}, 3*time.Second, 10*time.Millisecond, "expired state must be reclaimed once task protection is removed")
		} else {
			reg.Stop()
		}
	}

	t.Run("MemoryStorageSlowStartupNoRace", func(t *testing.T) {
		runScenario(t, false)
	})

	t.Run("BoltDBSlowStartupAndReopenProtection", func(t *testing.T) {
		runScenario(t, true)
	})
}

func startSlowStoppingTaskForReloadTest(t *testing.T, initialDataID int, budget time.Duration) (mgr *Manager, mainCfg cfg.Config, confPath string, logPath string, unblockStop func()) {
	t.Helper()
	t.Cleanup(outputgse.SetActiveReliableForTest(true))
	t.Cleanup(input.ResetFileOwnershipForTest)
	t.Cleanup(input.SetStatePublisherForTest(func(beat.Event) {}))

	confDir := t.TempDir()
	logDir := t.TempDir()
	logPath = filepath.Join(logDir, "reload.log")
	require.NoError(t, os.WriteFile(logPath, []byte("line\n"), 0o600))

	confPath = filepath.Join(confDir, "a.conf")
	require.NoError(t, os.WriteFile(confPath, []byte(fmt.Sprintf(`local:
  - dataid: %d
    paths:
      - %s
`, initialDataID, logPath)), 0o600))

	mainCfg = cfg.Config{
		FileIdentifier: "inode",
		SecConfigs:     []cfg.SecConfigItem{{Path: confDir, Pattern: "*.conf"}},
	}
	beatDone := make(chan struct{})
	mgr, err := NewManager(mainCfg, beatDone)
	require.NoError(t, err)
	mgr.reloadBudget = budget

	releaseStop := make(chan struct{})
	var stopOnce, releaseOnce sync.Once
	unblockStop = func() {
		releaseOnce.Do(func() {
			close(releaseStop)
		})
	}
	mgr.stopTaskFunc = func(tk *task.Task) error {
		if tk != nil && tk.Config != nil && tk.Config.DataID == initialDataID {
			stopOnce.Do(func() {
				<-releaseStop
			})
		}
		return tk.Stop()
	}

	require.NoError(t, mgr.Start())
	t.Cleanup(func() {
		unblockStop()
		_ = mgr.Stop()
		close(beatDone)
	})
	return mgr, mainCfg, confPath, logPath, unblockStop
}

// TestReliableDeferredStoppingSurvivesSubsequentInvalidReload covers PR #157 comment:
// when a valid reload enters ReloadDeferredStopping and a subsequent invalid config returns
// ReloadRejected, the original pendingSnapshot must keep waitingForStop=true so exiting stopping
// task still triggers the valid pending reload automatically.
func TestReliableDeferredStoppingSurvivesSubsequentInvalidReload(t *testing.T) {
	mgr, mainCfg, confA, logA, unblockStop := startSlowStoppingTaskForReloadTest(t, 7101, 80*time.Millisecond)

	// 1. Valid replacement genuinely hits ReloadDeferredStopping because stopping 7101 exceeds reloadBudget.
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 7102
    paths:
      - %s
`, logA)), 0o600))
	res1 := mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadDeferredStopping, res1.Status)

	func() {
		mgr.reloadMu.Lock()
		defer mgr.reloadMu.Unlock()
		require.NotNil(t, mgr.pendingSnapshot)
		assert.True(t, mgr.pendingSnapshot.waitingForStop)
		mgr.tasksMu.RLock()
		stoppingLen := len(mgr.stoppingTasks)
		mgr.tasksMu.RUnlock()
		assert.Equal(t, 1, stoppingLen)
	}()

	// 2. Subsequent invalid YAML returns ReloadRejected without clearing waitingForStop.
	require.NoError(t, os.WriteFile(confA, []byte("local:\n  - dataid: [broken\n"), 0o600))
	res2 := mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res2.Status)

	func() {
		mgr.reloadMu.Lock()
		defer mgr.reloadMu.Unlock()
		require.NotNil(t, mgr.pendingSnapshot)
		assert.True(t, mgr.pendingSnapshot.waitingForStop)
	}()

	// 3. Release stopping 7101 so the real stopping goroutine finishes Stop() -> onStoppingTaskExited -> auto-applies 7102.
	unblockStop()
	require.Eventually(t, func() bool {
		mgr.reloadMu.Lock()
		defer mgr.reloadMu.Unlock()
		if mgr.pendingSnapshot != nil {
			return false
		}
		mgr.tasksMu.RLock()
		defer mgr.tasksMu.RUnlock()
		if len(mgr.stoppingTasks) != 0 || len(mgr.tasks) != 1 {
			return false
		}
		for _, tk := range mgr.tasks {
			return tk.Config != nil && tk.Config.DataID == 7102
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "valid deferred reload 7102 must auto-apply after stopping task exits")
}

// TestReliableDelayedReloadFailureRollsBackOriginalTask covers PR #157 comment:
// when replacing an active task exceeds reloadBudget and enters ReloadDeferredStopping,
// a subsequent failure starting the new task (e.g. output_format: typo) during delayed apply
// must still roll back the original task using replacedOldByNewID preserved on reloadSnapshot,
// both on direct replay and after a superseding reload while stopping.
func TestReliableDelayedReloadFailureRollsBackOriginalTask(t *testing.T) {
	t.Run("DirectDelayedReplayRollsBack", func(t *testing.T) {
		mgr, mainCfg, confA, logA, unblockStop := startSlowStoppingTaskForReloadTest(t, 7201, 80*time.Millisecond)

		require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 7202
    paths:
      - %s
    output_format: typo
`, logA)), 0o600))

		res := mgr.ReloadWithSource(mainCfg, "sigusr1")
		assert.Equal(t, ReloadDeferredStopping, res.Status)

		func() {
			mgr.reloadMu.Lock()
			defer mgr.reloadMu.Unlock()
			require.NotNil(t, mgr.pendingSnapshot)
			assert.True(t, mgr.pendingSnapshot.waitingForStop)
			var mapped []int
			for id, tc := range mgr.pendingSnapshot.tasks {
				if tc.DataID == 7202 {
					for _, oldCfg := range mgr.pendingSnapshot.replacedOldByNewID[id] {
						mapped = append(mapped, oldCfg.DataID)
					}
				}
			}
			assert.Equal(t, []int{7201}, mapped, "reconcileSnapshotLocked must record 7202 -> [7201] in pendingSnapshot")
		}()

		unblockStop()
		require.Eventually(t, func() bool {
			lastRes := mgr.LastReloadResult()
			if lastRes.Status != ReloadRejected || !strings.Contains(lastRes.Reason, "formatter is not exists") {
				return false
			}
			mgr.tasksMu.RLock()
			defer mgr.tasksMu.RUnlock()
			if len(mgr.stoppingTasks) != 0 || len(mgr.tasks) != 1 {
				return false
			}
			for _, tk := range mgr.tasks {
				return tk.Config != nil && tk.Config.DataID == 7201
			}
			return false
		}, 5*time.Second, 20*time.Millisecond, "delayed reload failure must roll back original task 7201")
	})

	t.Run("SupersededWhileStoppingRollsBack", func(t *testing.T) {
		mgr, mainCfg, confA, logA, unblockStop := startSlowStoppingTaskForReloadTest(t, 7211, 80*time.Millisecond)

		// First reload moves 7211 into stoppingTasks and records 7212 -> [7211].
		require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 7212
    paths:
      - %s
`, logA)), 0o600))
		res1 := mgr.ReloadWithSource(mainCfg, "sigusr1")
		assert.Equal(t, ReloadDeferredStopping, res1.Status)

		// Second superseding reload while 7211 is still stopping replaces 7212 with failing 7213.
		require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 7213
    paths:
      - %s
    output_format: typo
`, logA)), 0o600))
		res2 := mgr.ReloadWithSource(mainCfg, "sigusr1")
		assert.Equal(t, ReloadDeferredStopping, res2.Status)

		func() {
			mgr.reloadMu.Lock()
			defer mgr.reloadMu.Unlock()
			require.NotNil(t, mgr.pendingSnapshot)
			assert.True(t, mgr.pendingSnapshot.waitingForStop)
			var mapped []int
			for id, tc := range mgr.pendingSnapshot.tasks {
				if tc.DataID == 7213 {
					for _, oldCfg := range mgr.pendingSnapshot.replacedOldByNewID[id] {
						mapped = append(mapped, oldCfg.DataID)
					}
				}
			}
			assert.Equal(t, []int{7211}, mapped, "superseding reload must preserve original rollback target 7211 for 7213")
		}()

		unblockStop()
		require.Eventually(t, func() bool {
			lastRes := mgr.LastReloadResult()
			if lastRes.Status != ReloadRejected || !strings.Contains(lastRes.Reason, "formatter is not exists") {
				return false
			}
			mgr.tasksMu.RLock()
			defer mgr.tasksMu.RUnlock()
			if len(mgr.stoppingTasks) != 0 || len(mgr.tasks) != 1 {
				return false
			}
			for _, tk := range mgr.tasks {
				return tk.Config != nil && tk.Config.DataID == 7211
			}
			return false
		}, 5*time.Second, 20*time.Millisecond, "superseding delayed reload failure must roll back original task 7211")
	})
}

// TestReliableSameBatchStartFailureStillStartsDeferredTask covers PR #157 comment:
// in one reload batch, task A's new instance is deferred because its old instance is still
// stopping, while new task B fails to start (output_format: typo). Reload must still return
// ReloadRejected with B's error, keep waitingForStop=true, and auto-start A once the old
// instance exits.
func TestReliableSameBatchStartFailureStillStartsDeferredTask(t *testing.T) {
	mgr, mainCfg, confA, logA, unblockStop := startSlowStoppingTaskForReloadTest(t, 7301, 80*time.Millisecond)

	logB := filepath.Join(filepath.Dir(logA), "b.log")
	require.NoError(t, os.WriteFile(logB, []byte("b-line\n"), 0o600))

	confB := filepath.Join(filepath.Dir(confA), "b.conf")
	require.NoError(t, os.WriteFile(confB, []byte(fmt.Sprintf(`local:
  - dataid: 7303
    paths:
      - %s
    output_format: typo
`, logB)), 0o600))

	// Task A (7302) shares logA path with stopping old instance 7301 -> deferred;
	// Task B (7303) starts immediately in the same batch and fails in NewSender.
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 7302
    paths:
      - %s
`, logA)), 0o600))

	res := mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res.Status)
	assert.Contains(t, res.Reason, "formatter is not exists")

	var expectedTaskID string
	func() {
		mgr.reloadMu.Lock()
		defer mgr.reloadMu.Unlock()
		require.NotNil(t, mgr.pendingSnapshot)
		assert.True(t, mgr.pendingSnapshot.waitingForStop)
		for id, tc := range mgr.pendingSnapshot.tasks {
			if tc.DataID == 7302 {
				expectedTaskID = id
			}
		}
	}()
	require.NotEmpty(t, expectedTaskID)

	unblockStop()
	require.Eventually(t, func() bool {
		lastRes := mgr.LastReloadResult()
		if lastRes.Status != ReloadRejected || !strings.Contains(lastRes.Reason, "formatter is not exists") {
			return false
		}
		mgr.tasksMu.RLock()
		defer mgr.tasksMu.RUnlock()
		if len(mgr.stoppingTasks) != 0 || len(mgr.tasks) != 1 {
			return false
		}
		tk, ok := mgr.tasks[expectedTaskID]
		return ok && tk != nil && tk.Config != nil && tk.Config.DataID == 7302
	}, 5*time.Second, 20*time.Millisecond, "deferred task A (7302) must auto-start with expected task ID while keeping B's ReloadRejected error")
}

// TestReliablePathChangeRollbackDeferredWhileOldStopping covers PR #157 comment:
// when a replacement changes the path and fails to start (output_format: typo) while the old
// instance is still stopping, rollback of the old task is skipped and deferred; once the old
// instance exits, pending replay must roll back and restore the original task ID.
func TestReliablePathChangeRollbackDeferredWhileOldStopping(t *testing.T) {
	mgr, mainCfg, confA, logA, unblockStop := startSlowStoppingTaskForReloadTest(t, 7311, 80*time.Millisecond)

	var origTaskID string
	var origTaskConfigID string
	func() {
		mgr.tasksMu.RLock()
		defer mgr.tasksMu.RUnlock()
		require.Len(t, mgr.tasks, 1)
		for id, tk := range mgr.tasks {
			origTaskID = id
			origTaskConfigID = tk.Config.ID
		}
	}()
	require.NotEmpty(t, origTaskID)

	logB := filepath.Join(filepath.Dir(logA), "b.log")
	require.NoError(t, os.WriteFile(logB, []byte("b-line\n"), 0o600))

	// Same config slot, changed path + dataid + typo formatter:
	// new task is not blocked by path overlap, fails during startTask, and its rollback target
	// (7311) is still stopping in the same slot so rollback must be deferred until 7311 exits.
	require.NoError(t, os.WriteFile(confA, []byte(fmt.Sprintf(`local:
  - dataid: 7312
    paths:
      - %s
    output_format: typo
`, logB)), 0o600))

	res := mgr.ReloadWithSource(mainCfg, "sigusr1")
	assert.Equal(t, ReloadRejected, res.Status)
	assert.Contains(t, res.Reason, "formatter is not exists")
	assert.Contains(t, res.Reason, "rollback")
	assert.Contains(t, res.Reason, "old task still stopping")

	func() {
		mgr.reloadMu.Lock()
		defer mgr.reloadMu.Unlock()
		require.NotNil(t, mgr.pendingSnapshot)
		assert.True(t, mgr.pendingSnapshot.waitingForStop)
		mgr.tasksMu.RLock()
		stoppingLen := len(mgr.stoppingTasks)
		mgr.tasksMu.RUnlock()
		assert.Equal(t, 1, stoppingLen)
	}()

	unblockStop()
	require.Eventually(t, func() bool {
		lastRes := mgr.LastReloadResult()
		if lastRes.Status != ReloadRejected || !strings.Contains(lastRes.Reason, "formatter is not exists") {
			return false
		}
		mgr.tasksMu.RLock()
		defer mgr.tasksMu.RUnlock()
		if len(mgr.stoppingTasks) != 0 || len(mgr.tasks) != 1 {
			return false
		}
		tk, ok := mgr.tasks[origTaskID]
		return ok && tk != nil && tk.Config != nil && tk.Config.DataID == 7311 && tk.Config.ID == origTaskConfigID
	}, 5*time.Second, 20*time.Millisecond, "deferred rollback must restore original task 7311 after old instance exits")
}
