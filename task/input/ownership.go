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

package input

import (
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/logp"
	bkmonitoring "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/monitoring"
)

const ownershipConflictLogInterval = 10 * time.Second

var (
	ownershipMu            sync.Mutex
	fileOwnership          = make(map[string]string)
	lastOwnershipLogAt     time.Time
	suppressedConflictLogs int

	fileOwnershipConflictTotal = bkmonitoring.NewInt("file_ownership_conflict_total")
)

// ClaimFileOwnership claims process-wide runtime ownership of fileID for taskID.
// When another active task already owns fileID, ClaimFileOwnership returns false
// and records the conflict metric with throttled error logging.
func ClaimFileOwnership(fileID, taskID string) bool {
	if fileID == "" || taskID == "" {
		return true
	}

	ownershipMu.Lock()
	defer ownershipMu.Unlock()

	owner, ok := fileOwnership[fileID]
	if ok && owner != taskID {
		fileOwnershipConflictTotal.Add(1)
		now := time.Now()
		if lastOwnershipLogAt.IsZero() || now.Sub(lastOwnershipLogAt) >= ownershipConflictLogInterval {
			logp.L.Errorf(
				"file ownership conflict rejected: file_id=%s owner_task=%s contender_task=%s suppressed=%d",
				fileID, owner, taskID, suppressedConflictLogs,
			)
			lastOwnershipLogAt = now
			suppressedConflictLogs = 0
		} else {
			suppressedConflictLogs++
		}
		return false
	}

	fileOwnership[fileID] = taskID
	return true
}

// ReleaseTaskFileOwnership releases all file ownership entries held by taskID.
func ReleaseTaskFileOwnership(taskID string) {
	if taskID == "" {
		return
	}

	ownershipMu.Lock()
	defer ownershipMu.Unlock()

	for fileID, owner := range fileOwnership {
		if owner == taskID {
			delete(fileOwnership, fileID)
		}
	}
}

// ResetFileOwnershipForTest clears all runtime ownership state for isolated unit tests.
func ResetFileOwnershipForTest() {
	ownershipMu.Lock()
	defer ownershipMu.Unlock()

	fileOwnership = make(map[string]string)
	lastOwnershipLogAt = time.Time{}
	suppressedConflictLogs = 0
}
