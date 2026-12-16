// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.
// See the LICENSE file for details.

package task

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/beat"
	outputgse "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/output/gse"
	"github.com/elastic/beats/filebeat/input/file"
	_ "github.com/elastic/beats/filebeat/input/log"
	"github.com/elastic/beats/filebeat/util"
	"github.com/elastic/beats/libbeat/common"
	commonfile "github.com/elastic/beats/libbeat/common/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cfg "github.com/TencentBlueKing/bkunifylogbeat/config"
	"github.com/TencentBlueKing/bkunifylogbeat/registrar"
	"github.com/TencentBlueKing/bkunifylogbeat/task/filter"
	"github.com/TencentBlueKing/bkunifylogbeat/task/formatter"
	"github.com/TencentBlueKing/bkunifylogbeat/task/input"
	"github.com/TencentBlueKing/bkunifylogbeat/task/processor"
	"github.com/TencentBlueKing/bkunifylogbeat/task/sender"
)

func buildTestFileState(t *testing.T, path string, content string, offset int64) file.State {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err)
	st := file.NewState(info, path, "log", nil, "inode")
	st.Offset = offset
	st.Finished = true
	st.TTL = -1
	st.Timestamp = time.Now()
	return st
}

func makeReliableLogTaskConfig(t *testing.T, dataID int, paths []string, packageCount int, extra map[string]interface{}) *cfg.TaskConfig {
	t.Helper()
	vars := map[string]interface{}{
		"type":          "log",
		"dataid":        dataID,
		"paths":         paths,
		"output_format": "v2",
		"package_count": packageCount,
	}
	for k, v := range extra {
		vars[k] = v
	}
	rawCfg, err := common.NewConfigFrom(vars)
	require.NoError(t, err)
	beatCfg := cfg.Config{FileIdentifier: "inode"}
	tc, err := cfg.NewTaskConfig(beatCfg, rawCfg)
	require.NoError(t, err)
	return tc
}

// TestNewTaskReliableHistoricalStatesAndRollback covers T12:
// preloading 0/4/5/100 historical states during NewTask completes without deadlock,
// and failed NewTask construction cleanly rolls back goroutines and global state.
func TestNewTaskReliableHistoricalStatesAndRollback(t *testing.T) {
	restoreReliable := outputgse.SetActiveReliableForTest(true)
	defer restoreReliable()
	defer input.ResetFileOwnershipForTest()

	for _, count := range []int{0, 4, 5, 100} {
		t.Run(fmt.Sprintf("states_%d", count), func(t *testing.T) {
			dir := t.TempDir()
			var states []file.State
			for i := 0; i < count; i++ {
				p := filepath.Join(dir, fmt.Sprintf("app-%03d.log", i))
				states = append(states, buildTestFileState(t, p, fmt.Sprintf("line-%d\n", i), 5))
			}

			var mu sync.Mutex
			var metaEvents []registrar.MetadataOnlyState
			restoreStatePub := input.SetStatePublisherForTest(func(ev beat.Event) {
				mu.Lock()
				defer mu.Unlock()
				if meta, ok := ev.Private.(registrar.MetadataOnlyState); ok {
					metaEvents = append(metaEvents, meta)
				}
			})
			defer restoreStatePub()

			tc := makeReliableLogTaskConfig(t, 2001+count, []string{filepath.Join(dir, "*.log")}, 10, nil)
			beatDone := make(chan struct{})
			defer close(beatDone)

			doneCh := make(chan *Task, 1)
			errCh := make(chan error, 1)
			go func() {
				taskInst, err := NewTask(tc, beatDone, states)
				if err != nil {
					errCh <- err
					return
				}
				doneCh <- taskInst
			}()

			select {
			case err := <-errCh:
				t.Fatalf("NewTask(%d states) unexpected error: %v", count, err)
			case taskInst := <-doneCh:
				require.NotNil(t, taskInst)
				mu.Lock()
				gotCount := len(metaEvents)
				mu.Unlock()
				assert.Equal(t, count, gotCount, "initializing loadStates should emit metadata-only states directly without deadlock")
				require.NoError(t, taskInst.Stop())
			case <-time.After(5 * time.Second):
				t.Fatalf("NewTask(%d states) deadlocked", count)
			}
		})
	}

	t.Run("failure_rollback", func(t *testing.T) {
		dir := t.TempDir()
		sharedPath := filepath.Join(dir, "dup.log")
		_ = buildTestFileState(t, sharedPath, "hello\n", 0)

		tc1 := makeReliableLogTaskConfig(t, 3001, []string{sharedPath}, 10, map[string]interface{}{"scan_frequency": "10s"})
		tc2 := makeReliableLogTaskConfig(t, 3002, []string{sharedPath}, 10, map[string]interface{}{"scan_frequency": "10s"})
		// Force identical InputID on tc2 to simulate shared-input construction failure in reliable mode.
		tc2.InputID = tc1.InputID

		beatDone := make(chan struct{})
		defer close(beatDone)

		baseGoroutines := runtime.NumGoroutine()
		task1, err := NewTask(tc1, beatDone, nil)
		require.NoError(t, err)

		task2, err := NewTask(tc2, beatDone, nil)
		require.Error(t, err)
		assert.Nil(t, task2)

		require.NoError(t, task1.Stop())
		// Wait briefly for Filter/Processor/Sender/Input/Task goroutines to drain.
		require.Eventually(t, func() bool {
			return runtime.NumGoroutine() <= baseGoroutines+4
		}, 2*time.Second, 20*time.Millisecond)
	})
}

// TestReliableStateOrderingBehindCachedRows covers T02 and inode isolation in Sender.cache (T13):
// state-only events must travel sequentially through Filter -> Processor -> Sender -> Task,
// flushing cached payload rows for the same file identity without overtaking them.
func TestReliableStateOrderingBehindCachedRows(t *testing.T) {
	restoreReliable := outputgse.SetActiveReliableForTest(true)
	defer restoreReliable()
	defer input.ResetFileOwnershipForTest()

	dir := t.TempDir()
	pathA := filepath.Join(dir, "service.log")
	state1 := buildTestFileState(t, pathA, "row1\nrow2\n", 10)

	// Recreate the same path with a distinct inode to simulate rotation during buffering.
	rotatedPath := filepath.Join(dir, "service.log.1")
	require.NoError(t, os.Rename(pathA, rotatedPath))
	state1.Source = rotatedPath
	state2 := buildTestFileState(t, pathA, "newfile-row1\n", 13)
	state2SameName := state2
	state2SameName.Source = pathA
	state1SameName := state1
	state1SameName.Source = pathA // same Source path, distinct FileStateOS/inode!

	var pubMu sync.Mutex
	var published []beat.Event
	prevPub := publishBeatEvent
	publishBeatEvent = func(ev beat.Event) bool {
		pubMu.Lock()
		defer pubMu.Unlock()
		published = append(published, ev)
		return true
	}
	defer func() { publishBeatEvent = prevPub }()

	tc := makeReliableLogTaskConfig(t, 4001, []string{pathA}, 10, map[string]interface{}{
		"delimiter": "|",
		"filters": []map[string]interface{}{
			{
				"conditions": []map[string]interface{}{
					{"index": 2, "op": "include", "key": "KEEP"},
				},
			},
		},
	})
	beatDone := make(chan struct{})
	defer close(beatDone)

	taskInst, err := NewTask(tc, beatDone, nil)
	require.NoError(t, err)
	defer taskInst.Stop()

	// Send line for inode1 (kept in Sender cache because package_count=10).
	d1 := &util.Data{Event: beat.Event{Fields: beat.MapStr{"data": "a|KEEP"}}}
	state1Row := state1SameName
	state1Row.Offset = 7
	d1.SetState(state1Row)
	require.True(t, taskInst.input.OnEvent(d1))

	// Send line for inode2 (same Source path, distinct inode -> separate cache bucket).
	d2 := &util.Data{Event: beat.Event{Fields: beat.MapStr{"data": "b|KEEP"}}}
	state2Row := state2SameName
	state2Row.Offset = 7
	d2.SetState(state2Row)
	require.True(t, taskInst.input.OnEvent(d2))

	// Send state-only update for inode1 (Offset=20): must pass Filter(delimiter="|") & Processor,
	// flush inode1's cached row together with Offset=20, and never leak inode2's cached row!
	s1 := &util.Data{Event: beat.Event{Fields: nil}}
	state1Cursor := state1SameName
	state1Cursor.Offset = 20
	s1.SetState(state1Cursor)
	require.True(t, taskInst.input.OnEvent(s1))

	require.Eventually(t, func() bool {
		pubMu.Lock()
		defer pubMu.Unlock()
		return len(published) >= 1
	}, 2*time.Second, 10*time.Millisecond)

	// Immediately inspect the first flushed event: must contain ONLY inode1's row with Offset=20.
	pubMu.Lock()
	firstEv := published[0]
	pubMu.Unlock()
	require.NotNil(t, firstEv.Fields)
	firstState, ok := firstEv.Private.(file.State)
	require.True(t, ok)
	assert.Equal(t, uint64(20), uint64(firstState.Offset))
	assert.Equal(t, commonfile.GetOSState(mustStat(t, rotatedPath)), firstState.FileStateOS)
	items := firstEv.Fields["items"].([]beat.MapStr)
	require.Len(t, items, 1)
	assert.Equal(t, "a|KEEP", items[0]["data"])
}

func TestAllFormattersWithTrailingStateOnlyEvent(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "fmt.log")
	stPayload := buildTestFileState(t, logPath, "line1\n", 6)
	stCursor := stPayload
	stCursor.Offset = 24

	for _, fmtName := range []string{"v1", "v2", "unifytlogc", "tqos"} {
		t.Run(fmtName, func(t *testing.T) {
			tc := makeReliableLogTaskConfig(t, 4100, []string{logPath}, 10, map[string]interface{}{
				"output_format": fmtName,
			})
			factory, err := formatter.FindFormatterFactory(fmtName)
			require.NoError(t, err)
			f, err := factory(tc)
			require.NoError(t, err)

			ev1 := &util.Data{Event: beat.Event{Texts: []string{"hello-log"}}}
			ev1.SetState(stPayload)
			ev2 := &util.Data{Event: beat.Event{Fields: nil}}
			ev2.SetState(stCursor)

			formatted := f.Format([]*util.Data{ev1, ev2})
			require.NotNil(t, formatted)

			onlyState := f.Format([]*util.Data{ev2})
			assert.Nil(t, onlyState)
		})
	}
}

func TestFileOwnershipTableIsolation(t *testing.T) {
	input.ResetFileOwnershipForTest()
	defer input.ResetFileOwnershipForTest()

	assert.True(t, input.ClaimFileOwnership("inode-1", "task-a"))
	assert.True(t, input.ClaimFileOwnership("inode-1", "task-a"), "same owner should re-claim idempotently")
	assert.False(t, input.ClaimFileOwnership("inode-1", "task-b"), "contender task must be rejected")

	input.ReleaseTaskFileOwnership("task-a")
	assert.True(t, input.ClaimFileOwnership("inode-1", "task-b"), "contender can claim after owner releases")
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info
}

// Keep unused imports intentionally absent; suppress compile checks for node helpers.
var (
	_ = filter.NewFilters
	_ = processor.NewProcessors
	_ = sender.NewSender
)
