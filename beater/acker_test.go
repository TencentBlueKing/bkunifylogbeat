// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.

package beater

import (
	"testing"
	"time"

	bkStorage "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/storage"
	"github.com/elastic/beats/filebeat/input/file"
	beatfile "github.com/elastic/beats/libbeat/common/file"

	cfg "github.com/TencentBlueKing/bkunifylogbeat/config"
	"github.com/TencentBlueKing/bkunifylogbeat/registrar"
)

func TestAckGateDrainsInFlightAndUnblocksLateCallbacks(t *testing.T) {
	bkStorage.InitMemory()
	t.Cleanup(bkStorage.Close)
	ResetAckGate()
	t.Cleanup(ResetAckGate)

	r, err := registrar.New(cfg.Registry{
		FlushTimeout: time.Hour,
		GcFrequency:  time.Hour,
	}, "inode")
	if err != nil {
		t.Fatalf("registrar.New failed: %v", err)
	}
	prevReg := Registrar
	Registrar = r
	t.Cleanup(func() { Registrar = prevReg })

	st := file.State{
		Source:         "/tmp/a.log",
		Offset:         42,
		FileIdentifier: "inode",
		FileStateOS:    beatfile.StateOS{Inode: 1, Device: 1},
	}

	// 1. MetadataOnlyState routes to MetadataChannel, normal file.State routes to Channel.
	AckEvents([]interface{}{registrar.MetadataOnlyState{State: st}, st})
	select {
	case got := <-r.MetadataChannel:
		if len(got) != 1 || got[0].Offset != 42 {
			t.Fatalf("unexpected MetadataChannel item: %+v", got)
		}
	default:
		t.Fatal("expected MetadataOnlyState on MetadataChannel")
	}
	select {
	case got := <-r.Channel:
		if len(got) != 1 || got[0].Offset != 42 {
			t.Fatalf("unexpected Channel item: %+v", got)
		}
	default:
		t.Fatal("expected file.State on Channel")
	}

	// 2. Late callback after BeginAckShutdown returns immediately without blocking even when Registrar.Channel is full.
	for i := 0; i < cap(r.Channel); i++ {
		r.Channel <- []file.State{st}
	}
	if unfinished := BeginAckShutdown(100 * time.Millisecond); unfinished != 0 {
		t.Fatalf("unfinished = %d, want 0", unfinished)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		AckEvents([]interface{}{st})
	}()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("late AckEvents blocked after BeginAckShutdown")
	}
}
