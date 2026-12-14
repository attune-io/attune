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
	"strings"
	"time"
)

// rateLimiterDeadlineSnippet is the plain text from
// golang.org/x/time/rate when the reserved wait is longer than the
// context deadline. client-go wraps it. There is no typed error.
const rateLimiterDeadlineSnippet = "would exceed context deadline"

// holdReadContext is the context for List and Get inside a stayTrue
// condition. Pass the suite context (package ctx), never the poll
// context. The child keeps the suite deadline and suite cancellation.
// It does not carry the 20s or 70s poll deadline.
func holdReadContext(suite context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(suite)
}

func rateLimiterWouldExceedDeadline(err error) bool {
	for err != nil {
		if strings.Contains(err.Error(), rateLimiterDeadlineSnippet) {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

// stayTrue polls cond until ctx ends.
// The first call runs immediately. A later call waits on a ticker.
// A false result fails immediately, including (false, nil) on an
// already-canceled context.
// The rate-limiter deadline string ("would exceed context deadline")
// is not that failure. While the poll context is open, stayTrue waits
// for the next tick and tries again. Once the poll context is done,
// it returns nil.
// Any other error fails immediately.
// The deadline passing while cond is still true is success.
// interval must be greater than zero.
func stayTrue(ctx context.Context, interval time.Duration, cond func(context.Context) (bool, error)) error {
	if interval <= 0 {
		return fmt.Errorf("stayTrue: interval must be > 0, got %s", interval)
	}
	if cond == nil {
		return errors.New("stayTrue: nil condition")
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	return stayTrueLoop(ctx, cond, ticker.C)
}

func stayTrueLoop(ctx context.Context, cond func(context.Context) (bool, error), ticks <-chan time.Time) error {
	for {
		ok, err := cond(ctx)
		// A Get cancelled by this deadline is not a broken invariant.
		// The rate-limiter deadline string is the same class: the poll
		// ended before a token was available. Check both before !ok.
		// Callers return (false, err) on API errors, and err is ctx.Err()
		// when the window ended mid-read.
		if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil
		}
		if err != nil && rateLimiterWouldExceedDeadline(err) {
			// Clear err before falling through. A finished poll is
			// success, and returning nil while err is set fails nilerr.
			if ctx.Err() == nil {
				select {
				case <-ctx.Done():
				case <-ticks:
					continue
				}
			}
			err = nil
			ok = true
		}
		if err != nil {
			return fmt.Errorf("stayTrue: condition error: %w", err)
		}
		if !ok {
			return errors.New("stayTrue: condition became false")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticks:
		}
	}
}
