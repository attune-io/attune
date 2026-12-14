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
	"fmt"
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

func wrappedRateDeadline(n int) error {
	return fmt.Errorf("client rate limiter Wait returned an error: %w",
		fmt.Errorf("rate: Wait(n=%d) would exceed context deadline", n))
}

func TestStayTrue_RateLimiterDeadlineAlreadyExpired(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var calls atomic.Int32
	err := stayTrue(ctx, time.Hour, func(context.Context) (bool, error) {
		calls.Add(1)
		return false, wrappedRateDeadline(1)
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
}

func TestStayTrue_RateLimiterDeadlineInnerStringAlreadyExpired(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := stayTrue(ctx, time.Hour, func(context.Context) (bool, error) {
		return false, errors.New("rate: Wait(n=2) would exceed context deadline")
	})
	require.NoError(t, err)
}

func TestStayTrue_RateLimiterDeadlineRetriesWhileOpen(t *testing.T) {
	drift := errors.New("memory changed")
	ticks := make(chan time.Time, 1)
	var calls atomic.Int32
	err := stayTrueLoop(context.Background(), func(context.Context) (bool, error) {
		if calls.Add(1) == 1 {
			ticks <- time.Now()
			return false, wrappedRateDeadline(1)
		}
		return false, drift
	}, ticks)
	require.ErrorIs(t, err, drift)
	require.Equal(t, int32(2), calls.Load())
}

func TestStayTrue_LimiterBurstErrorStillFails(t *testing.T) {
	burst := fmt.Errorf("rate: Wait(n=1) exceeds limiter's burst 10")
	wrapped := fmt.Errorf("client rate limiter Wait returned an error: %w", burst)
	err := stayTrueLoop(context.Background(), func(context.Context) (bool, error) {
		return false, wrapped
	}, nil)
	require.ErrorIs(t, err, burst)

	plain := errors.New("rate: Wait(n=1) exceeds limiter's burst 10")
	err = stayTrueLoop(context.Background(), func(context.Context) (bool, error) {
		return false, plain
	}, nil)
	require.ErrorIs(t, err, plain)
}

func TestStayTrue_AlreadyCancelledOtherErrorStillFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	boom := errors.New("boom")
	err := stayTrue(ctx, time.Hour, func(context.Context) (bool, error) {
		return false, boom
	})
	require.ErrorIs(t, err, boom)
}

func TestHoldReadContext_DropsPollDeadlineKeepsSuiteCancel(t *testing.T) {
	suite, suiteCancel := context.WithTimeout(context.Background(), time.Hour)
	defer suiteCancel()
	poll, pollCancel := context.WithTimeout(suite, time.Nanosecond)
	defer pollCancel()
	<-poll.Done()

	readCtx, readCancel := holdReadContext(suite)
	defer readCancel()

	suiteDeadline, suiteOK := suite.Deadline()
	readDeadline, readOK := readCtx.Deadline()
	pollDeadline, pollOK := poll.Deadline()
	require.True(t, suiteOK)
	require.True(t, readOK)
	require.True(t, pollOK)
	require.True(t, readDeadline.Equal(suiteDeadline))
	require.False(t, readDeadline.Equal(pollDeadline))
	select {
	case <-readCtx.Done():
		t.Fatal("read context closed while the suite is active")
	default:
	}
	require.NoError(t, readCtx.Err())

	suiteCancel()
	<-readCtx.Done()
	require.ErrorIs(t, readCtx.Err(), context.Canceled)
}

func TestHoldReadContext_SuiteDeadlineCancelsRead(t *testing.T) {
	suite, suiteCancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer suiteCancel()
	<-suite.Done()

	readCtx, readCancel := holdReadContext(suite)
	defer readCancel()
	<-readCtx.Done()
	require.ErrorIs(t, readCtx.Err(), context.DeadlineExceeded)
}
