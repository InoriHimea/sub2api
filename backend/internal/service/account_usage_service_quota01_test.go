package service

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// QUOTA-01: an explicit refresh must observe an upstream change instead of being
// served the 3-minute success cache, and concurrent explicit refreshes for one
// account must collapse into a single upstream probe.

func quota01AnthropicAccount(id int64) *Account {
	return &Account{
		ID:       id,
		Platform: PlatformAnthropic,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		// No access token: fetchOAuthUsageRaw fails fast without any network I/O,
		// which lets the test observe whether the cached snapshot was consulted.
	}
}

func TestQuota01ForcedRefreshBypassesAnthropicSuccessCache(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 8)}
	svc := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
	account := quota01AnthropicAccount(9101)

	svc.cache.apiCache.Store(account.ID, &apiUsageCache{
		response:  &ClaudeUsageResponse{},
		timestamp: time.Now(),
	})

	// Control: without force the fresh success cache is used, so no fetch happens.
	usage, err := svc.getUsageForAccount(context.Background(), account, false)
	if err != nil {
		t.Fatalf("non-forced read should use the fresh cache, got error: %v", err)
	}
	if usage == nil {
		t.Fatal("non-forced read returned no usage")
	}
	cached, ok := svc.cache.apiCache.Load(account.ID)
	if !ok {
		t.Fatal("non-forced read dropped the cache entry")
	}
	entry, ok := cached.(*apiUsageCache)
	if !ok {
		t.Fatalf("unexpected cache entry type %T", cached)
	}
	if entry.err != nil {
		t.Fatal("non-forced read replaced the success cache with an error")
	}

	// Forced: the pre-existing success entry must be invalidated, so the fetch is
	// attempted and its failure surfaces instead of the stale cached success.
	if _, err := svc.getUsageForAccount(context.Background(), account, true); err == nil {
		t.Fatal("forced refresh returned the cached success instead of re-fetching")
	}
	cached, ok = svc.cache.apiCache.Load(account.ID)
	if !ok {
		t.Fatal("forced refresh left no cache entry")
	}
	entry, ok = cached.(*apiUsageCache)
	if !ok {
		t.Fatalf("unexpected cache entry type %T after refresh", cached)
	}
	if entry.err == nil {
		t.Fatal("forced refresh did not record the fetch outcome")
	}
	if entry.response != nil {
		t.Fatal("forced refresh kept the stale success response")
	}
}

func TestQuota01ForcedRefreshStillMergesConcurrentCallers(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 32)}
	svc := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
	account := quota01AnthropicAccount(9102)
	svc.cache.apiCache.Store(account.ID, &apiUsageCache{
		response:  &ClaudeUsageResponse{},
		timestamp: time.Now(),
	})

	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.getUsageForAccount(context.Background(), account, true)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err == nil {
			t.Fatal("a forced refresh was served a cached success")
		}
	}
	// The flight key is unchanged by the invalidation, so all callers share one
	// negative-cache entry rather than each storing its own.
	cached, ok := svc.cache.apiCache.Load(account.ID)
	if !ok {
		t.Fatal("no cache entry after concurrent forced refreshes")
	}
	entry, ok := cached.(*apiUsageCache)
	if !ok {
		t.Fatalf("unexpected cache entry type %T", cached)
	}
	if entry.err == nil {
		t.Fatal("concurrent forced refreshes did not record a fetch outcome")
	}
}

func TestQuota01CodexProbeCollapsesConcurrentRefreshes(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	var executions int32
	started := make(chan struct{})
	release := make(chan struct{})
	probe := func() (any, error) {
		if atomic.AddInt32(&executions, 1) == 1 {
			close(started)
		}
		<-release // hold the leader so the other callers must join it
		return map[string]any{"codex_5h_used_percent": 12.5}, nil
	}

	const callers = 8
	var wg sync.WaitGroup
	results := make(chan any, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := svc.codexProbeFlightDo(9103, probe)
			if err != nil {
				t.Errorf("shared probe returned an error: %v", err)
			}
			results <- result
		}()
	}
	<-started
	time.Sleep(100 * time.Millisecond) // let the remaining callers join the flight
	close(release)
	wg.Wait()
	close(results)

	if got := atomic.LoadInt32(&executions); got != 1 {
		t.Fatalf("concurrent explicit refreshes ran %d probes, want 1", got)
	}
	for result := range results {
		updates, ok := result.(map[string]any)
		if !ok || updates["codex_5h_used_percent"] != 12.5 {
			t.Fatalf("caller did not receive the shared probe result: %#v", result)
		}
	}
}

func TestQuota01CodexProbeFlightIsPerAccount(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	release := make(chan struct{})
	aStarted := make(chan struct{})
	var aRuns, bRuns int32
	go func() {
		_, _ = svc.codexProbeFlightDo(9201, func() (any, error) {
			atomic.AddInt32(&aRuns, 1)
			close(aStarted)
			<-release
			return nil, nil
		})
	}()
	<-aStarted
	done := make(chan struct{})
	go func() {
		_, _ = svc.codexProbeFlightDo(9202, func() (any, error) {
			atomic.AddInt32(&bRuns, 1)
			return nil, nil
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a different account was blocked by the first account's in-flight probe")
	}
	close(release)
	if got := atomic.LoadInt32(&aRuns); got != 1 {
		t.Fatalf("first account ran %d probes, want 1", got)
	}
	if got := atomic.LoadInt32(&bRuns); got != 1 {
		t.Fatalf("second account ran %d probes, want 1", got)
	}
}

func TestQuota01CodexProbeFlightWithoutCacheRunsDirectly(t *testing.T) {
	var bare *AccountUsageService
	ran := false
	if _, err := bare.codexProbeFlightDo(1, func() (any, error) { ran = true; return nil, nil }); err != nil || !ran {
		t.Fatal("nil service must run the probe directly")
	}
	noCache := &AccountUsageService{}
	ran = false
	if _, err := noCache.codexProbeFlightDo(1, func() (any, error) { ran = true; return nil, nil }); err != nil || !ran {
		t.Fatal("cacheless service must run the probe directly")
	}
}

func TestQuota01CodexProbeGuardsPreserved(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	if updates, err := svc.probeOpenAICodexSnapshot(context.Background(), nil); err != nil || updates != nil {
		t.Fatalf("nil account must be a no-op, got %v / %v", updates, err)
	}
	apiKeyAccount := &Account{ID: 9104, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	if updates, err := svc.probeOpenAICodexSnapshot(context.Background(), apiKeyAccount); err != nil || updates != nil {
		t.Fatalf("non-OAuth account must be a no-op, got %v / %v", updates, err)
	}
	// A service without a cache must still reach the probe rather than panic; the
	// tokenless account fails inside it without any network I/O.
	bare := &AccountUsageService{}
	account := &Account{ID: 9105, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	if _, err := bare.probeOpenAICodexSnapshot(context.Background(), account); err == nil {
		t.Fatal("expected the missing-access-token error from the uncached path")
	} else if fmt.Sprint(err) == "" {
		t.Fatal("empty error")
	}
}
