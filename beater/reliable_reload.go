// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.
// See the LICENSE file for details.

package beater

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/logp"
	bkmonitoring "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/monitoring"
	"github.com/elastic/beats/filebeat/input/file"
	"github.com/elastic/beats/libbeat/monitoring"

	cfg "github.com/TencentBlueKing/bkunifylogbeat/config"
	"github.com/TencentBlueKing/bkunifylogbeat/registrar"
	"github.com/TencentBlueKing/bkunifylogbeat/task"
	"github.com/TencentBlueKing/bkunifylogbeat/utils"
)

const defaultReliableReloadBudget = 5 * time.Second

var (
	managerReloadDeferred      = bkmonitoring.NewInt("manager_reload_deferred", monitoring.Gauge)
	managerReloadRejectedTotal = bkmonitoring.NewInt("manager_reload_rejected_total")
)

// ReloadStatus represents the outcome of a versioned reliable reload attempt.
type ReloadStatus string

const (
	ReloadApplied          ReloadStatus = "applied"
	ReloadDeferred         ReloadStatus = "deferred"
	ReloadDeferredStopping ReloadStatus = "deferred_stopping"
	ReloadRejected         ReloadStatus = "rejected"
)

// ReloadResult summarizes one versioned reliable reload execution.
type ReloadResult struct {
	Version uint64
	Status  ReloadStatus
	Elapsed time.Duration
	Reason  string
}

type reloadSnapshot struct {
	version  uint64
	config   cfg.Config
	tasks    map[string]*cfg.TaskConfig
	source   string
	deadline time.Time
}

type stoppingTask struct {
	id   string
	cfg  *cfg.TaskConfig
	task *task.Task
	done chan struct{}
}

// ReloadWithSource performs versioned reliable reload using strict secondary config
// parsing, static validation, bounded task teardown, and anti-double-read stopping
// tracking.
func (m *Manager) ReloadWithSource(config cfg.Config, source string) ReloadResult {
	startAt := time.Now()
	version := m.reloadVersion.Add(1)

	if m.stopped.Load() {
		return ReloadResult{
			Version: version,
			Status:  ReloadRejected,
			Elapsed: time.Since(startAt),
			Reason:  "manager stopped",
		}
	}

	parsedTasks, err := cfg.GetTasksStrict(config)
	if err == nil {
		err = validateReliableTasks(config, parsedTasks)
	}
	if err != nil {
		managerReloadRejectedTotal.Add(1)
		res := ReloadResult{
			Version: version,
			Status:  ReloadRejected,
			Elapsed: time.Since(startAt),
			Reason:  err.Error(),
		}
		logp.L.Errorf(
			"[Reload] version=%d source=%s status=%s elapsed_ms=%d reason=%s",
			res.Version, source, res.Status, res.Elapsed.Milliseconds(), res.Reason,
		)
		m.reloadMu.Lock()
		m.lastReloadResult = res
		m.reloadMu.Unlock()
		return res
	}

	budget := m.reloadBudget
	if budget <= 0 {
		budget = defaultReliableReloadBudget
	}
	snap := &reloadSnapshot{
		version:  version,
		config:   config,
		tasks:    parsedTasks,
		source:   source,
		deadline: startAt.Add(budget),
	}

	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	if m.stopped.Load() {
		res := ReloadResult{
			Version: version,
			Status:  ReloadRejected,
			Elapsed: time.Since(startAt),
			Reason:  "manager stopped",
		}
		m.lastReloadResult = res
		return res
	}

	res := m.reconcileSnapshotLocked(snap, startAt)
	m.lastReloadResult = res
	return res
}

// TriggerPendingReload notifies the reload coordinator outside the caller goroutine
// (for example GseClient's unblock callback) to replay any deferred reload snapshot.
func (m *Manager) TriggerPendingReload() {
	if m == nil || m.stopped.Load() {
		return
	}
	go func() {
		_ = m.ApplyPendingReload()
	}()
}

// ApplyPendingReload replays the latest deferred reload snapshot if one exists.
func (m *Manager) ApplyPendingReload() ReloadResult {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	return m.applyPendingReloadLocked()
}

// LastReloadResult returns the most recent reliable reload outcome (primarily for tests).
func (m *Manager) LastReloadResult() ReloadResult {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	return m.lastReloadResult
}

func (m *Manager) snapshotTaskConfigs() ([]*cfg.TaskConfig, string) {
	m.tasksMu.RLock()
	configs := make([]*cfg.TaskConfig, 0, len(m.tasks)+len(m.stoppingTasks))
	fileIdentifier := m.config.FileIdentifier
	for _, t := range m.tasks {
		if t != nil && t.Config != nil {
			configs = append(configs, t.Config)
		}
	}
	for _, st := range m.stoppingTasks {
		if st != nil && st.cfg != nil {
			configs = append(configs, st.cfg)
		}
	}
	m.tasksMu.RUnlock()
	if fileIdentifier == "" {
		fileIdentifier = "inode"
	}
	return configs, fileIdentifier
}

// ProtectedStateIDs computes the file.State.ID set for files currently matched by
// active and stopping tasks without calling back into Registrar or blocking on reloadMu.
// It returns (nil, false) before Manager.Start completes or if file discovery fails,
// so Registrar defers state GC cleanly while keeping ACKs and persistence active.
func (m *Manager) ProtectedStateIDs() (map[string]struct{}, bool) {
	if m == nil || !m.started.Load() {
		return nil, false
	}
	configs, fileIdentifier := m.snapshotTaskConfigs()

	protected := make(map[string]struct{})
	for _, tc := range configs {
		matched, _, err := matchTaskFiles(tc, false)
		if err != nil {
			return nil, false
		}
		for _, af := range matched {
			info, statErr := os.Stat(af.Path)
			if statErr != nil {
				if os.IsNotExist(statErr) {
					continue
				}
				return nil, false
			}
			if info.IsDir() {
				continue
			}
			st := file.NewState(info, af.Path, "log", nil, fileIdentifier)
			if id := st.ID(); id != "" {
				protected[id] = struct{}{}
			}
		}
	}
	return protected, true
}

// ActiveMatchedFiles returns all concrete file descriptors currently matched by active
// and stopping tasks. It returns (nil, false) until Manager.Start completes or if
// any task glob fails, forcing cold-start recovery throttling to stay conservative.
func (m *Manager) ActiveMatchedFiles() ([]ActiveMatchedFile, bool) {
	if m == nil || !m.started.Load() {
		return nil, false
	}
	configs, _ := m.snapshotTaskConfigs()

	byPath := make(map[string]ActiveMatchedFile)
	order := make([]string, 0)
	for _, tc := range configs {
		matched, _, err := matchTaskFiles(tc, true)
		if err != nil {
			return nil, false
		}
		for _, af := range matched {
			if prev, exists := byPath[af.Path]; exists {
				byPath[af.Path] = mergeActiveMatchedFile(prev, af)
			} else {
				byPath[af.Path] = af
				order = append(order, af.Path)
			}
		}
	}
	files := make([]ActiveMatchedFile, 0, len(order))
	for _, p := range order {
		files = append(files, byPath[p])
	}
	return files, true
}

func (m *Manager) applyPendingReloadLocked() ReloadResult {
	if m.stopped.Load() || m.pendingSnapshot == nil {
		return ReloadResult{Status: ReloadApplied}
	}

	startAt := time.Now()
	budget := m.reloadBudget
	if budget <= 0 {
		budget = defaultReliableReloadBudget
	}
	snap := &reloadSnapshot{
		version:  m.pendingSnapshot.version,
		config:   m.pendingSnapshot.config,
		tasks:    m.pendingSnapshot.tasks,
		source:   "deferred_apply",
		deadline: startAt.Add(budget),
	}
	res := m.reconcileSnapshotLocked(snap, startAt)
	m.lastReloadResult = res
	return res
}

func mapReplacedOldTasks(removeTasks map[string]*task.Task, addTasks map[string]*cfg.TaskConfig) map[string][]*cfg.TaskConfig {
	result := make(map[string][]*cfg.TaskConfig)
	if len(removeTasks) == 0 || len(addTasks) == 0 {
		return result
	}

	oldIDs := make([]string, 0, len(removeTasks))
	for id := range removeTasks {
		oldIDs = append(oldIDs, id)
	}
	sort.Strings(oldIDs)

	newIDs := make([]string, 0, len(addTasks))
	for id := range addTasks {
		newIDs = append(newIDs, id)
	}
	sort.Strings(newIDs)

	claimedOld := make(map[string]bool, len(oldIDs))
	claimedNew := make(map[string]bool, len(newIDs))

	// Pass 1: associate by path overlap (physical log stream replacement),
	// so config index shifts or secondary file renames still pair cleanly.
	for _, oldID := range oldIDs {
		t := removeTasks[oldID]
		if t == nil || t.Config == nil {
			continue
		}
		var matches []string
		for _, newID := range newIDs {
			if tasksMayOverlap(t.Config, addTasks[newID]) {
				matches = append(matches, newID)
			}
		}
		if len(matches) > 0 {
			claimedOld[oldID] = true
			for _, newID := range matches {
				result[newID] = append(result[newID], t.Config)
				claimedNew[newID] = true
			}
		}
	}

	// Pass 2: associate remaining pairs by exact SourceSlot (sec:<file>#<idx> / main#<idx>)
	// for in-place config slot edits where paths themselves were modified.
	slotToNewID := make(map[string]string, len(newIDs))
	ambiguousSlots := make(map[string]bool)
	for _, newID := range newIDs {
		if claimedNew[newID] {
			continue
		}
		slot := addTasks[newID].SourceSlot
		if slot == "" {
			continue
		}
		if _, dup := slotToNewID[slot]; dup {
			ambiguousSlots[slot] = true
			continue
		}
		slotToNewID[slot] = newID
	}
	for _, oldID := range oldIDs {
		if claimedOld[oldID] {
			continue
		}
		t := removeTasks[oldID]
		if t == nil || t.Config == nil || t.Config.SourceSlot == "" {
			continue
		}
		slot := t.Config.SourceSlot
		if ambiguousSlots[slot] {
			continue
		}
		if newID, ok := slotToNewID[slot]; ok {
			result[newID] = append(result[newID], t.Config)
			claimedOld[oldID] = true
		}
	}
	return result
}

func (m *Manager) reconcileSnapshotLocked(snap *reloadSnapshot, startAt time.Time) ReloadResult {
	reloadTasks := make(map[string]*cfg.TaskConfig)
	removeTasks := make(map[string]*task.Task)
	addTasks := make(map[string]*cfg.TaskConfig)

	m.tasksMu.RLock()
	for taskID, taskInst := range m.tasks {
		if newCfg, ok := snap.tasks[taskID]; ok {
			if taskInst.Config != nil && taskInst.Config.Same(newCfg) {
				reloadTasks[taskID] = newCfg
				continue
			}
		}
		removeTasks[taskID] = taskInst
	}

	for taskID, newCfg := range snap.tasks {
		if origin, ok := m.tasks[taskID]; ok {
			if origin.Config != nil && origin.Config.Same(newCfg) {
				continue
			}
		}
		addTasks[taskID] = newCfg
	}
	stoppingCount := len(m.stoppingTasks)
	m.tasksMu.RUnlock()

	replacedOldByNewID := mapReplacedOldTasks(removeTasks, addTasks)

	blocked := m.isOutputBlocked != nil && m.isOutputBlocked()
	if (len(removeTasks) > 0 || stoppingCount > 0) && blocked {
		m.pendingSnapshot = snap
		managerReloadDeferred.Set(1)
		res := ReloadResult{
			Version: snap.version,
			Status:  ReloadDeferred,
			Elapsed: time.Since(startAt),
			Reason:  "output blocked",
		}
		logp.L.Infof(
			"[Reload] version=%d source=%s status=%s elapsed_ms=%d stopping=%d reason=%s",
			res.Version, snap.source, res.Status, res.Elapsed.Milliseconds(), stoppingCount, res.Reason,
		)
		return res
	}

	// 仅在真正应用本代次快照时再切换资源/自适应参数，避免与 deferred 旧任务产生并发竞争（P1-05）。
	utils.SetResourceLimit(snap.config.MaxCpuLimit, snap.config.CpuCheckTimes)
	if err := m.configureAdaptiveScan(snap.config.AdaptiveScan); err != nil {
		logp.L.Errorf("configure adaptive scan failed: %v", err)
	}

	var currentStopping []*stoppingTask
	if len(removeTasks) > 0 {
		ids := make([]string, 0, len(removeTasks))
		for id := range removeTasks {
			ids = append(ids, id)
		}
		sort.Strings(ids)

		m.tasksMu.Lock()
		for _, id := range ids {
			t := removeTasks[id]
			delete(m.tasks, id)
			taskActive.Sub(1)
			taskStop.Add(1)

			st := &stoppingTask{
				id:   id,
				cfg:  t.Config,
				task: t,
				done: make(chan struct{}),
			}
			m.stoppingTasks[id] = st
			currentStopping = append(currentStopping, st)
		}
		m.tasksMu.Unlock()

		for _, st := range currentStopping {
			go func(entry *stoppingTask) {
				if err := entry.task.Stop(); err != nil {
					logp.L.Errorf("stop task fail, taskID=>%s, err=>%v", entry.id, err)
					taskError.Add(1)
				}
				m.wg.Done()
				close(entry.done)
				m.onStoppingTaskExited(entry)
			}(st)
		}
	}

	// Bounded wait up to snap.deadline without fixed unconditional sleep.
	for _, entry := range currentStopping {
		remaining := time.Until(snap.deadline)
		if remaining <= 0 {
			break
		}
		timer := time.NewTimer(remaining)
		select {
		case <-entry.done:
			timer.Stop()
			m.tasksMu.Lock()
			if cur, ok := m.stoppingTasks[entry.id]; ok && cur == entry {
				delete(m.stoppingTasks, entry.id)
			}
			m.tasksMu.Unlock()
		case <-timer.C:
		}
	}
	// Sweep any entry that finished right before we proceed.
	m.tasksMu.Lock()
	for _, entry := range currentStopping {
		select {
		case <-entry.done:
			if cur, ok := m.stoppingTasks[entry.id]; ok && cur == entry {
				delete(m.stoppingTasks, entry.id)
			}
		default:
		}
	}
	m.tasksMu.Unlock()

	var lastStates []file.State
	if Registrar != nil {
		lastStates = registrar.ResetStates(Registrar.GetStates())
	}

	startTaskFn := m.startTask
	if m.startTaskFunc != nil {
		startTaskFn = m.startTaskFunc
	}

	deferredByStopping := false
	var startErrors []string
	if len(addTasks) > 0 {
		addIDs := make([]string, 0, len(addTasks))
		for id := range addTasks {
			addIDs = append(addIDs, id)
		}
		sort.Strings(addIDs)

		for _, id := range addIDs {
			taskCfg := addTasks[id]
			if m.blockedByStoppingLocked(taskCfg) {
				deferredByStopping = true
				logp.L.Warnf("[Reload] version=%d deferring start of task %s while overlapping old task is still stopping", snap.version, id)
				continue
			}
			if err := startTaskFn(taskCfg, lastStates); err != nil {
				logp.L.Errorf("start task fail, taskID=>%s, err=>%v", id, err)
				startErrors = append(startErrors, fmt.Sprintf("%s: %v", id, err))
				// 按本轮显式新旧替换关联回滚原任务，确认已退出且无活跃/退出冲突后再恢复（P1-02）。
				for _, oldCfg := range replacedOldByNewID[id] {
					if m.blockedByStoppingLocked(oldCfg) {
						msg := fmt.Sprintf("rollback %s skipped: old task still stopping", oldCfg.ID)
						logp.L.Errorf("[Reload] version=%d %s", snap.version, msg)
						startErrors = append(startErrors, msg)
						continue
					}
					if m.overlapsActiveTaskLocked(oldCfg) {
						msg := fmt.Sprintf("rollback %s skipped: conflicts with active task", oldCfg.ID)
						logp.L.Errorf("[Reload] version=%d %s", snap.version, msg)
						startErrors = append(startErrors, msg)
						continue
					}
					if rbErr := startTaskFn(oldCfg, lastStates); rbErr != nil {
						msg := fmt.Sprintf("rollback %s failed: %v", oldCfg.ID, rbErr)
						logp.L.Errorf("[Reload] version=%d %s", snap.version, msg)
						startErrors = append(startErrors, msg)
					} else {
						logp.L.Warnf("[Reload] version=%d rolled back old task %s after new task %s start failure", snap.version, oldCfg.ID, id)
					}
				}
			}
			taskReload.Add(1)
		}
	}

	if len(removeTasks) > 0 && len(reloadTasks) > 0 {
		for taskID := range reloadTasks {
			if err := m.reloadTask(taskID); err != nil {
				logp.L.Errorf("reload task fail, taskID=>%s, err=>%v", taskID, err)
			}
		}
	}

	if len(startErrors) > 0 {
		managerReloadRejectedTotal.Add(1)
		m.pendingSnapshot = snap
		managerReloadDeferred.Set(1)
		res := ReloadResult{
			Version: snap.version,
			Status:  ReloadRejected,
			Elapsed: time.Since(startAt),
			Reason:  strings.Join(startErrors, "; "),
		}
		logp.L.Errorf(
			"[Reload] version=%d source=%s status=%s elapsed_ms=%d reason=%s",
			res.Version, snap.source, res.Status, res.Elapsed.Milliseconds(), res.Reason,
		)
		return res
	}

	m.tasksMu.RLock()
	remainingStopping := len(m.stoppingTasks)
	activeCount := len(m.tasks)
	m.tasksMu.RUnlock()

	if remainingStopping > 0 || deferredByStopping {
		m.pendingSnapshot = snap
		managerReloadDeferred.Set(1)
		res := ReloadResult{
			Version: snap.version,
			Status:  ReloadDeferredStopping,
			Elapsed: time.Since(startAt),
			Reason:  fmt.Sprintf("%d stopping task(s) did not exit within budget", remainingStopping),
		}
		logp.L.Warnf(
			"[Reload] version=%d source=%s status=%s elapsed_ms=%d reason=%s",
			res.Version, snap.source, res.Status, res.Elapsed.Milliseconds(), res.Reason,
		)
		return res
	}

	m.pendingSnapshot = nil
	managerReloadDeferred.Set(0)
	m.tasksMu.Lock()
	m.config = snap.config
	m.tasksMu.Unlock()
	res := ReloadResult{
		Version: snap.version,
		Status:  ReloadApplied,
		Elapsed: time.Since(startAt),
	}
	logp.L.Infof(
		"[Reload] version=%d source=%s status=%s elapsed_ms=%d active_tasks=%d",
		res.Version, snap.source, res.Status, res.Elapsed.Milliseconds(), activeCount,
	)
	return res
}

func (m *Manager) overlapsActiveTaskLocked(candidate *cfg.TaskConfig) bool {
	if candidate == nil {
		return false
	}
	m.tasksMu.RLock()
	defer m.tasksMu.RUnlock()
	if _, sameID := m.tasks[candidate.ID]; sameID {
		return true
	}
	for _, t := range m.tasks {
		if t == nil || t.Config == nil {
			continue
		}
		if candidate.InputID != "" && t.Config.InputID == candidate.InputID {
			return true
		}
		if tasksMayOverlap(candidate, t.Config) {
			return true
		}
	}
	return false
}

func (m *Manager) blockedByStoppingLocked(taskCfg *cfg.TaskConfig) bool {
	if taskCfg == nil {
		return false
	}
	m.tasksMu.RLock()
	defer m.tasksMu.RUnlock()
	if _, sameID := m.stoppingTasks[taskCfg.ID]; sameID {
		return true
	}
	for _, st := range m.stoppingTasks {
		if st != nil && st.cfg != nil {
			if taskCfg.InputID != "" && st.cfg.InputID == taskCfg.InputID {
				return true
			}
			if tasksMayOverlap(taskCfg, st.cfg) {
				return true
			}
		}
	}
	return false
}

func (m *Manager) onStoppingTaskExited(entry *stoppingTask) {
	if entry == nil {
		return
	}
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	m.tasksMu.Lock()
	if cur, ok := m.stoppingTasks[entry.id]; ok && cur == entry {
		delete(m.stoppingTasks, entry.id)
	}
	m.tasksMu.Unlock()
	if m.stopped.Load() || m.pendingSnapshot == nil || m.lastReloadResult.Status != ReloadDeferredStopping {
		return
	}
	if m.isOutputBlocked != nil && m.isOutputBlocked() {
		return
	}
	_ = m.applyPendingReloadLocked()
}
