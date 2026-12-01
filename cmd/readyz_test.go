/*
Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.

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

package main

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// readyzChecker mirrors the closure registered on /readyz in main.go.
// Keep the timeout and error string in sync with the production closure.
func readyzChecker(waitForSync func(context.Context) bool) func(*http.Request) error {
	return func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), 500*time.Millisecond)
		defer cancel()
		if waitForSync(ctx) {
			return nil
		}
		return fmt.Errorf("informer cache not synced")
	}
}

// TestReadyzCheckerReturnsFastWhenCacheNotSynced verifies that the checker returns the
// error within the 500ms bound even if the caller's context has a longer deadline (e.g.
// kubelet timeoutSeconds: 1). Before the fix the checker would block until the caller
// cancelled, so kubelet would see "context deadline exceeded" with no body.
func TestReadyzCheckerReturnsFastWhenCacheNotSynced(t *testing.T) {
	neverSyncs := func(ctx context.Context) bool {
		<-ctx.Done() // blocks until the internal 500ms timeout fires
		return false
	}

	checker := readyzChecker(neverSyncs)

	// Simulate kubelet with timeoutSeconds: 1
	req, _ := http.NewRequest("GET", "/readyz", nil)
	callerCtx, callerCancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer callerCancel()
	req = req.WithContext(callerCtx)

	start := time.Now()
	err := checker(req)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error but got nil")
	}
	if err.Error() != "informer cache not synced" {
		t.Fatalf("expected 'informer cache not synced', got %q", err.Error())
	}
	// Must return within the 500ms bound, well before the 1s kubelet deadline
	if elapsed > 700*time.Millisecond {
		t.Fatalf("checker took %v — longer than 700ms, caller would have cancelled first", elapsed)
	}
	t.Logf("checker returned in %v with: %v ✓", elapsed, err)
}

// TestReadyzCheckerReturnsImmediatelyWhenSynced verifies the happy path:
// no delay when caches are already synced.
func TestReadyzCheckerReturnsImmediatelyWhenSynced(t *testing.T) {
	alreadySynced := func(ctx context.Context) bool { return true }

	checker := readyzChecker(alreadySynced)
	req, _ := http.NewRequest("GET", "/readyz", nil)
	req = req.WithContext(context.Background())

	start := time.Now()
	err := checker(req)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("expected nil but got: %v", err)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("checker took %v on synced cache — should be near-instant", elapsed)
	}
	t.Logf("checker returned in %v ✓", elapsed)
}
