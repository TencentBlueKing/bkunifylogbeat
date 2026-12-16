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

package beater

import (
	"sync"
	"sync/atomic"
	"time"

	libgsebeat "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/beat"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/logp"
	"github.com/elastic/beats/filebeat/input/file"

	"github.com/TencentBlueKing/bkunifylogbeat/registrar"
)

type ackGate struct {
	mu       sync.RWMutex
	closed   bool
	wg       sync.WaitGroup
	inFlight atomic.Int64
	stopping chan struct{}
	stopOnce sync.Once
}

func newAckGate() *ackGate {
	return &ackGate{
		stopping: make(chan struct{}),
	}
}

var (
	ackGateMu     sync.RWMutex
	globalAckGate = newAckGate()
)

// ResetAckGate 为新一轮运行实例重置全局 ACK 栅栏。
func ResetAckGate() {
	ackGateMu.Lock()
	globalAckGate = newAckGate()
	ackGateMu.Unlock()
}

func currentAckGate() *ackGate {
	ackGateMu.RLock()
	g := globalAckGate
	ackGateMu.RUnlock()
	return g
}

// BeginAckShutdown 停机 Stage 3：关闭新 ACK 接收入口，并在预算内等待已在途执行的 AckEvents 完成；
// 若预算到期，则通过 stopping 通道打断阻塞写 Registrar 的迟到回调，返回未完成计数。
func BeginAckShutdown(budget time.Duration) int64 {
	gate := currentAckGate()
	if gate == nil {
		return 0
	}

	// 短窗口让紧随 Output.Publish(ACK) 刚触发的 memqueue 回调有机会先入闸。
	if gate.inFlight.Load() > 0 && budget > 0 {
		settle := 50 * time.Millisecond
		if budget < settle {
			settle = budget
		}
		time.Sleep(settle)
		budget -= settle
	}

	gate.mu.Lock()
	gate.closed = true
	stopping := gate.stopping
	gate.mu.Unlock()

	done := make(chan struct{})
	go func() {
		gate.wg.Wait()
		close(done)
	}()

	if budget <= 0 {
		budget = time.Millisecond
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()

	select {
	case <-done:
		return 0
	case <-timer.C:
		gate.stopOnce.Do(func() {
			close(stopping)
		})
		return gate.inFlight.Load()
	}
}

// AckEvents 用于处理libbeat发送事件后的回调，确保事件至少发送一次
func AckEvents(data []interface{}) {
	gate := currentAckGate()
	var stopping <-chan struct{}
	if gate != nil {
		gate.mu.RLock()
		if gate.closed {
			gate.mu.RUnlock()
			return
		}
		gate.wg.Add(1)
		gate.inFlight.Add(1)
		stopping = gate.stopping
		gate.mu.RUnlock()
		defer func() {
			gate.inFlight.Add(-1)
			gate.wg.Done()
		}()
	}

	stateless := 0
	states := make([]file.State, 0, len(data))
	metaStates := make([]file.State, 0)
	for _, datum := range data {
		if datum == nil {
			stateless++
			continue
		}

		switch v := datum.(type) {
		case file.State:
			states = append(states, v)
		case registrar.MetadataOnlyState:
			metaStates = append(metaStates, v.State)
		case *registrar.MetadataOnlyState:
			if v != nil {
				metaStates = append(metaStates, v.State)
			} else {
				stateless++
			}
		default:
			stateless++
		}
	}

	reg := Registrar
	if len(metaStates) > 0 && reg != nil {
		select {
		case reg.MetadataChannel <- metaStates:
		case <-stopping:
			return
		}
	}

	if len(states) > 0 {
		logp.L.Debugw("stateful ack", "count", len(states))
		if reg != nil {
			select {
			case reg.Channel <- states:
			case <-stopping:
				return
			}
		}
	}

	if stateless > 0 {
		logp.L.Debugw("stateless ack", "count", stateless)
	}

	// The preview in-flight counter is retired here, after every Registrar
	// state update from this batch has been handed to the Registrar channel.
	// The call is a no-op unless libgse managed preview is enabled.
	libgsebeat.PublishAck(len(data))
}
