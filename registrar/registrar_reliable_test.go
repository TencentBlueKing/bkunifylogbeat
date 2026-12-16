// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.

package registrar

import (
	"path/filepath"
	"testing"
	"time"

	bkStorage "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/storage"
	"github.com/elastic/beats/filebeat/input/file"
	beatfile "github.com/elastic/beats/libbeat/common/file"

	cfg "github.com/TencentBlueKing/bkunifylogbeat/config"
)

func TestRegistrarStopDrainsChannelAndMetadataPreservesOffset(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "registrar.db")
	if err := bkStorage.Init(dbPath, nil); err != nil {
		t.Fatalf("bkStorage.Init failed: %v", err)
	}
	t.Cleanup(bkStorage.Close)

	r, err := New(cfg.Registry{
		FlushTimeout: time.Hour, // force Stop() drain + final flush to do all persistence
		GcFrequency:  time.Minute,
	}, "inode")
	if err != nil {
		t.Fatalf("New registrar failed: %v", err)
	}
	if cap(r.Channel) < 64 {
		t.Fatalf("Registrar.Channel cap = %d, want >= 64", cap(r.Channel))
	}
	if err := r.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	osState := beatfile.StateOS{Inode: 999, Device: 1}
	baseState := file.State{
		Source:         "/var/log/app.log",
		Offset:         100,
		Timestamp:      time.Now(),
		FileIdentifier: "inode",
		FileStateOS:    osState,
		Type:           "log",
	}
	baseState.Id = baseState.ID()

	// 1. Confirmed business ACK advances offset to 100.
	r.Channel <- []file.State{baseState}

	// 2. Metadata-only update with higher Offset=500 (e.g. sendFinalState) must NOT advance past 100.
	metaState := baseState
	metaState.Offset = 500
	metaState.Finished = true
	metaState.TTL = stateNotManage

	// Wait briefly until Channel item is processed before sending metadata update to ensure order.
	time.Sleep(30 * time.Millisecond)
	r.MetadataChannel <- []file.State{metaState}

	// 3. Another queued business ACK queued right before Stop() must be drained cleanly on Stop().
	nextState := baseState
	nextState.Offset = 200
	r.Channel <- []file.State{nextState}
	r.Stop()

	// Check final persisted offset in BoltDB after flushing.
	if err := bkStorage.CloseWithError(); err != nil {
		t.Fatalf("bkStorage.CloseWithError failed: %v", err)
	}

	// After Stop drained Channel(200), persisted offset in state store should be 200 (never 500).
	if got := r.states.FindPrevious(baseState); got.Offset != 200 {
		t.Fatalf("final registrar Offset = %d, want 200 (metadata 500 must not leak)", got.Offset)
	}

	// Also verify standalone MetadataOnly on existing offset 100 preserves 100.
	r.states.Update(baseState)
	r.onMetadataEvents([]file.State{metaState})
	if got := r.states.FindPrevious(baseState); got.Offset != 100 || !got.Finished {
		t.Fatalf("metadata update altered Offset: got Offset=%d Finished=%v, want 100/true", got.Offset, got.Finished)
	}
}
