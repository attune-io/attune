/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// inflightOverlap blocks each caller until at least two have entered.
// The 2s timer is the failure bound, not a pacing sleep.
type inflightOverlap struct {
	inflight atomic.Int32
	peak     atomic.Int32
	release  chan struct{}
	once     sync.Once
}

func newInflightOverlap() *inflightOverlap {
	return &inflightOverlap{release: make(chan struct{})}
}

// Errorf is allowed from the errgroup worker. Fatal is not: FailNow must
// run on the test goroutine.
func (o *inflightOverlap) enter(t *testing.T) (leave func()) {
	t.Helper()
	cur := o.inflight.Add(1)
	for {
		peak := o.peak.Load()
		if cur <= peak || o.peak.CompareAndSwap(peak, cur) {
			break
		}
	}
	if cur > 1 {
		o.once.Do(func() { close(o.release) })
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-o.release:
	case <-timer.C:
		t.Errorf("timed out waiting for inflight > 1 (peak %d)", o.peak.Load())
	}
	return func() { o.inflight.Add(-1) }
}
