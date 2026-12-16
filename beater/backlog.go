// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.
// See the LICENSE file for details.

package beater

import (
	"os"
	"path/filepath"
	"strings"

	bkcommon "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/common"
	"github.com/elastic/beats/filebeat/input/file"
	"github.com/elastic/beats/libbeat/monitoring"
)

const defaultActiveQueueBacklogThreshold int64 = 64

// NewBacklogChecker creates a recovery-exit BacklogChecker that measures both
// unread disk bytes across active task files (matching persistent offsets
// regardless of ResetStates Finished=true on cold start) and in-flight libbeat
// memqueue events. When file discovery or queue metrics are not ready or stat
// fails unexpectedly, it returns (false, false) so callers stay conservatively throttled.
func NewBacklogChecker(
	thresholdBytes int64,
	getActiveFiles func() ([]string, bool),
	getStates func() []file.State,
	getQueueActive func() (int64, bool),
) bkcommon.BacklogChecker {
	if thresholdBytes <= 0 {
		thresholdBytes = bkcommon.DefaultRecoveryBacklogThresholdBytes
	}

	return func() (hasBacklog bool, known bool) {
		var states []file.State
		if getStates != nil {
			states = getStates()
		} else {
			if Registrar == nil {
				return false, false
			}
			states = Registrar.GetStates()
		}

		var queueActive int64
		if getQueueActive != nil {
			var ok bool
			queueActive, ok = getQueueActive()
			if !ok {
				return false, false
			}
		} else {
			var ok bool
			queueActive, ok = readPipelineActiveEvents(monitoring.Default)
			if !ok {
				return false, false
			}
		}

		var totalUnread int64
		if getActiveFiles != nil {
			activeFiles, ready := getActiveFiles()
			if !ready {
				return false, false
			}

			stateByID := make(map[string]file.State, len(states))
			stateByPath := make(map[string]file.State, len(states))
			for _, st := range states {
				if id := st.ID(); id != "" {
					stateByID[id] = st
				}
				if st.Source != "" {
					stateByPath[filepath.Clean(st.Source)] = st
				}
			}

			seenInodes := make(map[string]struct{}, len(activeFiles))
			for _, path := range activeFiles {
				info, err := os.Stat(path)
				if err != nil {
					if os.IsNotExist(err) {
						continue
					}
					return false, false
				}
				if info.IsDir() {
					continue
				}
				diskState := file.NewState(info, path, "log", nil, "inode")
				fileID := diskState.ID()
				if fileID != "" {
					if _, dup := seenInodes[fileID]; dup {
						continue
					}
					seenInodes[fileID] = struct{}{}
				}

				st, ok := stateByID[fileID]
				if !ok {
					st, ok = stateByPath[filepath.Clean(path)]
				}
				if !ok {
					continue
				}
				if unread := info.Size() - st.Offset; unread > 0 {
					totalUnread += unread
				}
			}
		} else {
			for _, st := range states {
				if st.Source == "" {
					continue
				}
				info, err := os.Stat(st.Source)
				if err != nil {
					if os.IsNotExist(err) {
						continue
					}
					return false, false
				}
				if unread := info.Size() - st.Offset; unread > 0 {
					totalUnread += unread
				}
			}
		}

		hasBacklog = totalUnread > thresholdBytes || queueActive > defaultActiveQueueBacklogThreshold
		return hasBacklog, true
	}
}

type pipelineActiveVisitor struct {
	path       []string
	pendingKey string
	value      int64
	found      bool
}

func (v *pipelineActiveVisitor) OnRegistryStart() {
	v.path = append(v.path, v.pendingKey)
	v.pendingKey = ""
}

func (v *pipelineActiveVisitor) OnRegistryFinished() {
	if len(v.path) > 0 {
		v.path = v.path[:len(v.path)-1]
	}
	v.pendingKey = ""
}

func (v *pipelineActiveVisitor) OnKey(s string) {
	v.pendingKey = s
}

func (v *pipelineActiveVisitor) OnInt(i int64) {
	if v.found {
		return
	}
	parts := make([]string, 0, len(v.path)+1)
	for _, p := range v.path {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if v.pendingKey != "" {
		parts = append(parts, v.pendingKey)
	}
	if strings.Join(parts, ".") == "libbeat.pipeline.events.active" {
		v.value = i
		v.found = true
	}
}

func (*pipelineActiveVisitor) OnString(string)        {}
func (*pipelineActiveVisitor) OnBool(bool)            {}
func (*pipelineActiveVisitor) OnFloat(float64)        {}
func (*pipelineActiveVisitor) OnStringSlice([]string) {}

func readPipelineActiveEvents(reg *monitoring.Registry) (int64, bool) {
	if reg == nil {
		return 0, false
	}
	visitor := &pipelineActiveVisitor{}
	reg.Visit(monitoring.Full, visitor)
	return visitor.value, visitor.found
}
