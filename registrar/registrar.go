// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.
//
// License for bkunifylogbeat 蓝鲸日志采集器:
// --------------------------------------------------------------------
// Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated
// documentation files (the "Software"), to deal in the Software without restriction, including without limitation
// the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software,
// and to permit persons to whom the Software is furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all copies or substantial
// portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT
// LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN
// NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY,
// WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
// SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

package registrar

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/logp"
	bkmonitoring "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/monitoring"
	bkStorage "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/storage"
	"github.com/elastic/beats/filebeat/input/file"
	commonFile "github.com/elastic/beats/libbeat/common/file"
	"github.com/elastic/beats/libbeat/monitoring"

	cfg "github.com/TencentBlueKing/bkunifylogbeat/config"
	"github.com/TencentBlueKing/bkunifylogbeat/task/input/wineventlog"
)

const (
	registrarKey        = "registrar"
	timeKey             = "localtime"
	stateNanosecond     = 1
	stateNotManage      = -2
	stateKeyPrefix      = "state:"
	registrarChanCap    = 64

	stateGraceMigrationDeadlineKey = "state_grace_migration_deadline:v1"
)

// MetadataOnlyState 标记仅同步元数据的状态事件（用于构造期回放与任务移除 sendFinalState）。
// 若 Registrar 已存在同文件状态，必须保留原有 Offset 不向前推进。
type MetadataOnlyState struct {
	State file.State
}

var (
	registrarFlushed      = bkmonitoring.NewInt("registrar_flushed")
	registrarMarshalError = bkmonitoring.NewInt("registrar_marshal_error")
	registrarFiles        = bkmonitoring.NewInt("registrar_files", monitoring.Gauge)
)

// Registrar: 采集进度管理
type Registrar struct {
	Channel         chan []file.State
	MetadataChannel chan []file.State
	done            chan struct{}
	wg              sync.WaitGroup

	states       *file.States // Map with all file paths inside and the corresponding state
	gcRequired   bool         // gcRequired is set if registry state needs to be gc'ed before the next write
	flushTimeout time.Duration
	gcFrequency  time.Duration

	stateIDCache map[string]struct{} // 等待持久化的状态ID

	fileIdentifier string

	stateGrace            time.Duration
	now                   func() time.Time
	protectedCheckerMu    sync.RWMutex
	protectedStateChecker func() (map[string]struct{}, bool)
}

// New creates a new Registrar instance, updating the registry file on
// `file.State` updates. New fails if the file can not be opened or created.
func New(config cfg.Registry, fileIdentifier string) (*Registrar, error) {
	r := &Registrar{
		done: make(chan struct{}),
		wg:   sync.WaitGroup{},

		states:          file.NewStates(),
		Channel:         make(chan []file.State, registrarChanCap),
		MetadataChannel: make(chan []file.State, registrarChanCap),
		flushTimeout:    config.FlushTimeout,
		gcFrequency:     config.GcFrequency,

		stateIDCache: make(map[string]struct{}),

		fileIdentifier: fileIdentifier,

		stateGrace: config.StateGrace,
		now:        time.Now,
	}
	return r, r.Init()
}

// Init: 采集器启动时调用，同时对原采集器采集进度迁移
func (r *Registrar) Init() error {
	var states []file.State

	// set flush interval
	if r.flushTimeout > time.Second {
		bkStorage.SetFlushInterval(r.flushTimeout)
	}

	// get time
	str, err := bkStorage.Get(timeKey)
	if err != nil {
		if err == bkStorage.ErrNotFound {
			return nil
		} else {
			return fmt.Errorf("get %s from bkStorage error", timeKey)
		}
	}
	t, err := time.Parse(time.UnixDate, str)
	if err != nil {
		return fmt.Errorf("parse time error: %v", err)
	}

	// get v1 registrar key
	str, err = bkStorage.Get(registrarKey)
	if err != nil {
		if !errors.Is(err, bkStorage.ErrNotFound) {
			return fmt.Errorf("get %s from bkStorage err: %v", registrarKey, err)
		} else {
			// registrarKey 不存在的情况，说明是没有进度文件、或者已经迁移完成，直接从新的 key 获取进度
			values, err := bkStorage.List(stateKeyPrefix)
			if err != nil {
				return fmt.Errorf("list keys with prefix %s from bkStorage err: %v", stateKeyPrefix, err)
			}

			// merge states with two versions
			for _, v := range values {
				var state file.State
				err = json.Unmarshal([]byte(v), &state)
				if err != nil {
					logp.L.Errorf("json unmarshal single state error, %s", str)
					continue
				}
				states = append(states, state)
			}
		}
	} else {
		// 首次部署新版本，能拿到 registrarKey ，进行一次 key 的迁移
		err = json.Unmarshal([]byte(str), &states)
		if err != nil {
			logp.L.Errorf("json unmarshal error, %s", str)
			return fmt.Errorf("error decoding states: %s", err)
		}

		logp.L.Infof("load states from key=>%s and migrate to new key, count=>%d", registrarKey, len(states))

		// 将 registrarKey 的数据转存至新的 key 以及数据结构
		for _, state := range states {
			bytes, err := json.Marshal(state)
			if err != nil {
				logp.L.Errorf("Writing of registry for %s returned error: %v. Continuing...", state.ID(), err)
				continue
			}
			bkStorage.Set(r.getStateStorageKey(state), string(bytes), 0)
		}

		// 写入完成后，删除 registrarKey
		bkStorage.Del(registrarKey)

		logp.L.Infof("migrate states from key=>%s success, delete this key", registrarKey)

	}

	// storage 存储以 state.ID() 来作为 key
	// 当切换了不同的 fileIdentifier，state.ID() 会发生变化
	// 因此可能会出现 key 不同，但 state 代表了同一个文件的情况
	// 这里对 state 进行去重
	states = r.deduplicateStates(states)

	states = r.migrate(states)
	states, err = r.migrateLegacyStateGrace(states)
	if err != nil {
		return err
	}
	logp.L.Infof("load states: time=>%s, count=>%d, flush=>%s, gcFrequency=>%s",
		t, len(states), r.flushTimeout, r.gcFrequency)

	r.states.SetStates(ResetStates(states))
	return nil
}

// GetStates return the registrar states
func (r *Registrar) GetStates() []file.State {
	return r.states.GetStates()
}

// resetStates sets all states to finished and disable TTL on restart
// For all states covered by an input, TTL will be overwritten with the input value
func ResetStates(states []file.State) []file.State {
	for key, state := range states {
		state.Finished = true
		// Set ttl to -2 to easily spot which states are not managed by a input
		state.TTL = stateNotManage
		states[key] = state
	}
	return states
}

// Start start the registry.
func (r *Registrar) Start() error {
	r.wg.Add(1)
	go r.run()

	return nil
}

// Stop stops the registry. It waits until Run function finished.
func (r *Registrar) Stop() {
	logp.L.Info("Stopping Registrar")
	close(r.done)
	r.wg.Wait()
}

// SetProtectedStateChecker 注册受保护文件身份集合回调，防止可靠模式下仍在任务匹配或延迟重载中的状态被 gcStates 误清理。
// 回调返回 ready=false 表示任务保护范围尚未就绪（如启动中），gcStates 会本轮延后清理并保持 gcRequired=true。
func (r *Registrar) SetProtectedStateChecker(fn func() (map[string]struct{}, bool)) {
	r.protectedCheckerMu.Lock()
	r.protectedStateChecker = fn
	r.protectedCheckerMu.Unlock()
}

func (r *Registrar) run() {
	logp.L.Debug("registrar", "Starting Registrar")
	// Writes registry on shutdown
	flushTicker := time.NewTicker(r.flushTimeout)
	gcTicker := time.NewTicker(r.gcFrequency)

	defer func() {
		flushTicker.Stop()
		gcTicker.Stop()
		r.flushRegistry()
		r.wg.Done()
	}()

	for {
		select {
		case <-r.done:
			r.drainChannels()
			logp.L.Info("Ending Registrar")
			return
		case <-flushTicker.C:
			r.flushRegistry()
		case <-gcTicker.C:
			r.gcRequired = true
		case states := <-r.MetadataChannel:
			r.onMetadataEvents(states)
		case states := <-r.Channel:
			r.onEvents(states)
		}
	}
}

func (r *Registrar) drainChannels() {
	for {
		select {
		case states := <-r.MetadataChannel:
			r.onMetadataEvents(states)
		case states := <-r.Channel:
			r.onEvents(states)
		default:
			return
		}
	}
}

func (r *Registrar) onMetadataEvents(states []file.State) {
	logp.L.Debugf("registrar metadata state updates processed. Count: %d", len(states))

	ts := time.Now()
	for _, s := range states {
		if prev := r.states.FindPrevious(s); !prev.IsEmpty() {
			s.Offset = prev.Offset
		}
		if s.Type == wineventlog.WinLogFileStateType {
			r.states.UpdateWithTs(s, s.Timestamp)
		} else {
			r.states.UpdateWithTs(s, ts)
		}
		r.addStateIDCache(s.ID())
	}
}

// onEvents processes events received from the publisher pipeline
func (r *Registrar) onEvents(states []file.State) {
	logp.L.Debugf("registrar state updates processed. Count: %d", len(states))

	ts := time.Now()
	for _, s := range states {
		if s.Type == wineventlog.WinLogFileStateType {
			r.states.UpdateWithTs(s, s.Timestamp)
		} else {
			r.states.UpdateWithTs(s, ts)
		}
		r.addStateIDCache(s.ID())
	}
}

// flushRegistry writes the registry to disk.
func (r *Registrar) flushRegistry() {
	registrarFlushed.Add(1)

	// First clean up states
	r.gcStates()

	//采集文件数量
	registrarFiles.Set(int64(r.states.Count()))

	bkStorage.Set(timeKey, time.Now().Format(time.UnixDate), 0)

	// 将有变更的inode进度进行持久化
	for stateID := range r.stateIDCache {
		if state := r.states.FindPrevious(file.State{Id: stateID}); !state.IsEmpty() {
			bytes, err := json.Marshal(state)
			if err != nil {
				registrarMarshalError.Add(1)
				logp.L.Errorf("Writing of registry for %s returned error: %v. Continuing...", state.ID(), err)
				continue
			}
			bkStorage.Set(r.getStateStorageKey(state), string(bytes), 0)
		}
	}

	r.clearStateIDCache()

}

// deduplicateStates removes duplicate states from the list.
func (r *Registrar) deduplicateStates(states []file.State) []file.State {
	deduplicatedMap := make(map[string]file.State, len(states))
	for _, state := range states {
		// 设置去重依据
		state.FileIdentifier = r.fileIdentifier
		if _, ok := deduplicatedMap[state.ID()]; !ok {
			// 从未出现过的，添加到 map
			deduplicatedMap[state.ID()] = state
		} else if state.Timestamp.After(deduplicatedMap[state.ID()].Timestamp) {
			// 出现过，但是时间更新了，更新到 map
			deduplicatedMap[state.ID()] = state
		}
	}

	deduplicatedStates := make([]file.State, 0, len(deduplicatedMap))
	for _, state := range deduplicatedMap {
		deduplicatedStates = append(deduplicatedStates, state)
	}
	return deduplicatedStates
}

// migrate file state
func (r *Registrar) migrate(states []file.State) []file.State {
	if len(states) == 0 || states[0].Type != "" {
		return states
	}
	stateEmpty := commonFile.StateOS{}
	for key, state := range states {
		if state.FileStateOS == stateEmpty && state.Type == "" && state.Source != "" {
			fileInfo, err := os.Stat(state.Source)
			if err != nil {
				logp.L.Debugf("input", "stat(%s) failed: %s", state.Source, err)
				continue
			}
			state.Type = "log"
			state.Fileinfo = fileInfo
			state.FileStateOS = commonFile.GetOSState(state.Fileinfo)
			states[key] = state
		}
	}
	logp.L.Infof("migrate file states: %d", len(states))
	return states
}

// migrateLegacyStateGrace gives every eligible log state from an old registry one
// bounded grace window during the first upgrade. Old states do not contain
// GraceUntil, so no input can protect a state while its Pod is absent from this
// node.
//
// The migration uses the same node-wide state grace as all log inputs. A
// persisted deadline is shared by all restarts, so restarting the collector
// never extends the window. States already pending timed cleanup (TTL >= 0) are
// not revived.
func (r *Registrar) migrateLegacyStateGrace(states []file.State) ([]file.State, error) {
	if r.stateGrace <= 0 || len(states) == 0 {
		return states, nil
	}

	now := r.currentTime()
	deadline, err := r.loadOrCreateMigrationDeadline(now)
	if err != nil {
		return nil, err
	}
	if !now.Before(deadline) {
		return states, nil
	}

	migrated := 0
	for index, state := range states {
		if state.GraceUntil != nil || state.TTL >= 0 {
			continue
		}
		if state.Type != "" && state.Type != "log" {
			continue
		}

		state.GraceUntil = stateTimePtr(deadline)
		states[index] = state

		encoded, marshalErr := json.Marshal(state)
		if marshalErr != nil {
			return nil, fmt.Errorf("marshal migrated registry state %s: %w", state.ID(), marshalErr)
		}
		if setErr := bkStorage.Set(r.getStateStorageKey(state), string(encoded), 0); setErr != nil {
			return nil, fmt.Errorf("persist migrated registry state %s: %w", state.ID(), setErr)
		}
		migrated++
	}

	logp.L.Infof(
		"migrate legacy states to grace deadline=>%s, matched=>%d, total=>%d",
		deadline.Format(time.RFC3339Nano), migrated, len(states),
	)
	return states, nil
}

func (r *Registrar) loadOrCreateMigrationDeadline(now time.Time) (time.Time, error) {
	value, err := bkStorage.Get(stateGraceMigrationDeadlineKey)
	if err == nil {
		deadline, parseErr := time.Parse(time.RFC3339Nano, value)
		if parseErr != nil {
			return time.Time{}, fmt.Errorf("parse state grace migration deadline: %w", parseErr)
		}
		return deadline, nil
	}
	if !errors.Is(err, bkStorage.ErrNotFound) {
		return time.Time{}, fmt.Errorf("get state grace migration deadline: %w", err)
	}

	deadline := now.Add(r.stateGrace).UTC()
	if err = bkStorage.Set(stateGraceMigrationDeadlineKey, deadline.Format(time.RFC3339Nano), 0); err != nil {
		return time.Time{}, fmt.Errorf("persist state grace migration deadline: %w", err)
	}
	return deadline, nil
}

func (r *Registrar) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func stateTimePtr(value time.Time) *time.Time {
	return &value
}

// gcStates runs a registry Cleanup. The method check if more event in the
// registry can be gc'ed in the future. If no potential removable state is found,
// the gcEnabled flag is set to false, indicating the current registrar state being
// stable. New registry update events can re-enable state gc'ing.
func (r *Registrar) gcStates() {
	if !r.gcRequired {
		return
	}

	// 清理所有未在Input管理的states
	states := r.states.GetStates()
	if len(states) == 0 {
		return
	}

	r.protectedCheckerMu.RLock()
	checker := r.protectedStateChecker
	r.protectedCheckerMu.RUnlock()

	var protected map[string]struct{}
	if checker != nil {
		var ready bool
		protected, ready = checker()
		if !ready {
			return
		}
	}

	now := r.currentTime()
	protectedStates := make(map[string]file.State)
	for _, state := range states {
		if _, isProtected := protected[state.ID()]; isProtected {
			protectedStates[state.ID()] = state
			continue
		}
		if state.TTL == stateNotManage {
			if state.GraceUntil != nil && now.Before(*state.GraceUntil) {
				continue
			}
			state.GraceUntil = nil
			state.TTL = stateNanosecond
			r.states.Update(state)
			r.addStateIDCache(state.ID())
		}
	}

	// 直接清理已过期的文件，同时避免 Cleanup 因 TTL 或 GraceUntil 到期误删受保护状态。
	beforeCount := r.states.Count()
	cleanedStates, pendingClean := r.states.Cleanup()
	for _, protectedState := range protectedStates {
		prev := r.states.FindPrevious(file.State{Id: protectedState.ID()})
		if prev.IsEmpty() {
			r.states.Update(protectedState)
			cleanedStates--
		}
	}

	logp.L.Infof("Registrar states cleaned up. Before: %d, After: %d, Pending: %d",
		beforeCount, beforeCount-cleanedStates, pendingClean)

	// 比对gc前后的key，然后进行删除
	for _, state := range states {
		if _, isProtected := protectedStates[state.ID()]; isProtected {
			continue
		}
		newState := r.states.FindPrevious(file.State{Id: state.ID()})
		if newState.IsEmpty() {
			// 在新状态列表中不存在，则删除
			bkStorage.Del(r.getStateStorageKey(state))
		}
	}

	r.gcRequired = len(protectedStates) > 0
}

// addStateIDCache 将状态ID写入缓存
func (r *Registrar) addStateIDCache(stateID string) {
	r.stateIDCache[stateID] = struct{}{}
}

// clearStateIDCache 情况状态ID缓存
func (r *Registrar) clearStateIDCache() {
	r.stateIDCache = make(map[string]struct{})
}

// getStateStorageKey 获取 state 的存储 key
func (r *Registrar) getStateStorageKey(state file.State) string {
	return fmt.Sprintf("%s%s", stateKeyPrefix, state.ID())
}
