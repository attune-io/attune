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

package e2e_go

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStayTrue_TrueUntilCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time)
	started := make(chan struct{})
	var calls atomic.Int32
	errCh := make(chan error, 1)
	go func() {
		errCh <- stayTrueLoop(ctx, func(context.Context) (bool, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			return true, nil
		}, ticks)
	}()
	<-started
	select {
	case err := <-errCh:
		t.Fatalf("stayTrueLoop returned before cancel: %v", err)
	default:
	}
	cancel()
	require.NoError(t, <-errCh)
	require.Equal(t, int32(1), calls.Load())
}

func TestStayTrue_FalseOnLaterTick(t *testing.T) {
	ticks := make(chan time.Time, 1)
	var calls atomic.Int32
	err := stayTrueLoop(context.Background(), func(context.Context) (bool, error) {
		if calls.Add(1) == 1 {
			ticks <- time.Now()
			return true, nil
		}
		return false, nil
	}, ticks)
	require.EqualError(t, err, "stayTrue: condition became false")
	require.Equal(t, int32(2), calls.Load())
}

func TestStayTrue_ErrorOnLaterTick(t *testing.T) {
	sentinel := errors.New("boom")
	ticks := make(chan time.Time, 1)
	var calls atomic.Int32
	err := stayTrueLoop(context.Background(), func(context.Context) (bool, error) {
		if calls.Add(1) == 1 {
			ticks <- time.Now()
			return true, nil
		}
		return false, sentinel
	}, ticks)
	require.ErrorIs(t, err, sentinel)
	require.Equal(t, int32(2), calls.Load())
}

func TestStayTrue_RejectsNonPositiveInterval(t *testing.T) {
	for _, interval := range []time.Duration{0, -1} {
		called := false
		err := stayTrue(context.Background(), interval, func(context.Context) (bool, error) {
			called = true
			return true, nil
		})
		require.Error(t, err)
		require.False(t, called)
	}
}

func TestStayTrue_AlreadyCancelledTrue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var calls atomic.Int32
	err := stayTrue(ctx, time.Hour, func(context.Context) (bool, error) {
		calls.Add(1)
		return true, nil
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
}

func TestStayTrue_AlreadyCancelledFalse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := stayTrue(ctx, time.Hour, func(context.Context) (bool, error) {
		return false, nil
	})
	require.EqualError(t, err, "stayTrue: condition became false")
}

func TestStayTrue_AlreadyCancelledContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := stayTrue(ctx, time.Hour, func(context.Context) (bool, error) {
		return false, ctx.Err()
	})
	require.NoError(t, err)
}
