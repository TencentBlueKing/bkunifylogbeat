// Tencent is pleased to support the open source community by making bkunifylogbeat 蓝鲸日志采集器 available.
//
// Copyright (C) 2021 THL A29 Limited, a Tencent company.  All rights reserved.
//
// bkunifylogbeat 蓝鲸日志采集器 is licensed under the MIT License.
// See the LICENSE file for details.

package beater

import (
	"os"
	"strings"

	bkcommon "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/common"
	"github.com/elastic/beats/filebeat/input/file"
	commonfile "github.com/elastic/beats/libbeat/common/file"
	"github.com/elastic/beats/libbeat/monitoring"
)

const defaultActiveQueueBacklogThreshold int64 = 64

// NewBacklogChecker creates a recovery-exit BacklogChecker that measures both
// unread disk bytes across active task files (strictly matched by inode identity
// regardless of ResetStates Finished=true on cold start, plus unseen-file startup
// offset policy) and in-flight libbeat memqueue events. When file discovery,
// start mode, or queue metrics are not ready or stat fails unexpectedly, it
// returns (false, false) so callers stay conservatively throttled.
func NewBacklogChecker(
	thresholdBytes int64,
	getActiveFiles func() ([]ActiveMatchedFile, bool),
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
			for _, st := range states {
				if st.FileStateOS == (commonfile.StateOS{}) {
					continue
				}
				stCopy := st
				stCopy.Id = ""
				stCopy.FileIdentifier = file.IdentifierInode
				id := stCopy.ID()
				if id == "" {
					continue
				}
				if prev, exists := stateByID[id]; !exists || st.Timestamp.After(prev.Timestamp) || (st.Timestamp.Equal(prev.Timestamp) && st.Offset > prev.Offset) {
					stateByID[id] = st
				}
			}

			seenInodes := make(map[string]struct{}, len(activeFiles))
			for _, af := range activeFiles {
				info, err := os.Stat(af.Path)
				if err != nil {
					if os.IsNotExist(err) {
						continue
					}
					return false, false
				}
				if info.IsDir() {
					continue
				}
				diskState := file.NewState(info, af.Path, "log", nil, file.IdentifierInode)
				fileID := diskState.ID()
				if fileID != "" {
					if _, dup := seenInodes[fileID]; dup {
						continue
					}
					seenInodes[fileID] = struct{}{}
				}

				if st, ok := stateByID[fileID]; ok {
					if unread := info.Size() - st.Offset; unread > 0 {
						totalUnread += unread
					}
					continue
				}

				// 无历史位点的新文件/轮转新 inode：禁止沿用同路径旧位点，按实际起读策略计入未读字节（P1-04）。
				if !af.StartModeKnown {
					return false, false
				}
				if !af.TailFiles {
					totalUnread += info.Size()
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
				if st.FileStateOS != (commonfile.StateOS{}) && !commonfile.GetOSState(info).IsSame(st.FileStateOS) {
					continue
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
