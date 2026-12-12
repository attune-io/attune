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
	"time"
)

// stayTrue polls cond until ctx ends.
// The first call runs immediately. A later call waits on a ticker.
// A false result or an error fails immediately.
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
		// Check that before !ok. Callers return (false, err) on API errors,
		// and err is ctx.Err() when the window ended mid-read.
		if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil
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
