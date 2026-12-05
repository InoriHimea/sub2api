//go:build unit

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// QUOTA-01c: one freshness envelope for every platform, an observational
// refresh-in-flight flag, and durable Antigravity quota that survives a restart
// and is retained (marked stale, never zeroed) when a probe fails.

func quota01cAnthropicAccount(id int64) *Account {
	return &Account{ID: id, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive}
}

func quota01cAntigravityAccount(id int64, extra map[string]any) *Account {
	if extra == nil {
		extra = map[string]any{}
	}
	return &Account{ID: id, Platform: PlatformAntigravity, Type: AccountTypeOAuth, Status: StatusActive, Extra: extra}
}

func TestQuota01cFreshnessFreshUpstreamReading(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	account := quota01cAnthropicAccount(9201)
	now := time.Now()
	info := &UsageInfo{UpdatedAt: &now}

	svc.observeUsageOutcome(account.ID, info, nil, now)
	svc.attachUsageFreshness(account, info, nil, now)

	f := info.Freshness
	if f == nil {
		t.Fatal("no freshness envelope attached")
	}
	if f.Status != UsageStatusFresh {
		t.Fatalf("status = %q, want fresh", f.Status)
	}
	if f.Source != UsageSourceUpstreamAPI {
		t.Fatalf("source = %q, want upstream_api", f.Source)
	}
	if f.LastSuccessAt == nil || !f.LastSuccessAt.Equal(now.UTC()) {
		t.Fatalf("last_success_at = %v, want %v", f.LastSuccessAt, now.UTC())
	}
	if f.FreshUntil == nil || !f.FreshUntil.Equal(now.Add(apiCacheTTL).UTC()) {
		t.Fatalf("fresh_until = %v, want now+%v", f.FreshUntil, apiCacheTTL)
	}
	if f.FailureCount != 0 || f.LastError != "" {
		t.Fatalf("clean reading reported failure: count=%d err=%q", f.FailureCount, f.LastError)
	}
}

func TestQuota01cFreshnessStaleAfterTTL(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	account := quota01cAnthropicAccount(9202)
	now := time.Now()
	old := now.Add(-apiCacheTTL - time.Minute)
	info := &UsageInfo{UpdatedAt: &old}

	svc.observeUsageOutcome(account.ID, info, nil, old)
	svc.attachUsageFreshness(account, info, nil, now)

	if info.Freshness.Status != UsageStatusStale {
		t.Fatalf("status = %q, want stale once the upstream TTL elapsed", info.Freshness.Status)
	}
	if info.Freshness.AgeSeconds < int(apiCacheTTL.Seconds()) {
		t.Fatalf("age_seconds = %d, want at least the TTL", info.Freshness.AgeSeconds)
	}
}

func TestQuota01cFailureRetainsLastSuccessAsStale(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	account := quota01cAnthropicAccount(9203)
	now := time.Now()
	old := now.Add(-30 * time.Second)

	svc.observeUsageOutcome(account.ID, &UsageInfo{UpdatedAt: &old}, nil, old)
	degraded := &UsageInfo{UpdatedAt: &now, Error: "usage API error: 429"}
	svc.observeUsageOutcome(account.ID, degraded, nil, now)
	svc.attachUsageFreshness(account, degraded, nil, now)

	f := degraded.Freshness
	if f.Status != UsageStatusStale {
		t.Fatalf("status = %q, want stale (a retained success exists)", f.Status)
	}
	if f.LastSuccessAt == nil || !f.LastSuccessAt.Equal(old.UTC()) {
		t.Fatalf("last_success_at = %v, want the earlier success %v, not the failure moment", f.LastSuccessAt, old.UTC())
	}
	if f.LastAttemptAt == nil || !f.LastAttemptAt.Equal(now.UTC()) {
		t.Fatalf("last_attempt_at = %v, want the failure moment", f.LastAttemptAt)
	}
	if f.FailureCount != 1 {
		t.Fatalf("failure_count = %d, want 1", f.FailureCount)
	}
	if f.LastError == "" {
		t.Fatal("last_error must surface the failure")
	}
}

func TestQuota01cNeverSucceededIsUnknown(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	account := quota01cAnthropicAccount(9204)
	now := time.Now()
	degraded := &UsageInfo{UpdatedAt: &now, Error: "usage API error: 401"}

	svc.observeUsageOutcome(account.ID, degraded, nil, now)
	svc.attachUsageFreshness(account, degraded, nil, now)

	if degraded.Freshness.Status != UsageStatusUnknown {
		t.Fatalf("status = %q, want unknown when no success was ever observed", degraded.Freshness.Status)
	}
	if degraded.Freshness.LastSuccessAt != nil {
		t.Fatal("last_success_at must stay unset when nothing ever succeeded")
	}
}

func TestQuota01cGeminiIsEstimated(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	account := &Account{ID: 9205, Platform: PlatformGemini, Status: StatusActive}
	now := time.Now()
	info := &UsageInfo{UpdatedAt: &now}

	svc.observeUsageOutcome(account.ID, info, nil, now)
	svc.attachUsageFreshness(account, info, nil, now)

	if info.Freshness.Status != UsageStatusEstimated {
		t.Fatalf("status = %q, want estimated (Gemini has no upstream quota API)", info.Freshness.Status)
	}
	if info.Freshness.Source != UsageSourceLocalEstimate {
		t.Fatalf("source = %q, want local_estimate", info.Freshness.Source)
	}
	if info.Freshness.FreshUntil != nil {
		t.Fatal("an estimate has no upstream expiry contract")
	}
}

func TestQuota01cPassiveSampleHasNoCacheTTL(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	// A setup-token account is header-sampled: it must not be judged against the
	// 3-minute active-probe cache window.
	account := &Account{ID: 9206, Platform: PlatformAnthropic, Type: AccountTypeSetupToken, Status: StatusActive}
	now := time.Now()
	sampled := now.Add(-30 * time.Minute)
	info := &UsageInfo{Source: "passive", UpdatedAt: &sampled}

	svc.attachUsageFreshness(account, info, nil, now)

	f := info.Freshness
	if f.Source != UsageSourcePassiveHeaders {
		t.Fatalf("source = %q, want passive_headers", f.Source)
	}
	if f.FreshUntil != nil {
		t.Fatal("a passive sample must not carry the active-probe TTL")
	}
	if f.Status != UsageStatusFresh {
		t.Fatalf("status = %q, want fresh: a good sample with no expiry contract", f.Status)
	}
	if f.LastSuccessAt == nil || !f.LastSuccessAt.Equal(sampled.UTC()) {
		t.Fatalf("last_success_at = %v, want the stored sample time", f.LastSuccessAt)
	}
}

func TestQuota01cRefreshInFlightVisibleAndCleared(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	account := quota01cAnthropicAccount(9207)
	now := time.Now()

	cleanup := svc.markUsageRefresh(account.ID)
	during := &UsageInfo{Source: "passive", UpdatedAt: &now}
	svc.attachUsageFreshness(account, during, nil, now)
	if !during.Freshness.RefreshInFlight || during.Freshness.RefreshStartedAt == nil {
		t.Fatal("a concurrent read must see the in-flight explicit refresh")
	}

	cleanup()
	after := &UsageInfo{Source: "passive", UpdatedAt: &now}
	svc.attachUsageFreshness(account, after, nil, now)
	if after.Freshness.RefreshInFlight || after.Freshness.RefreshStartedAt != nil {
		t.Fatal("the in-flight flag must clear when the refresh finishes")
	}

	// Idempotent cleanup: the deferred safety net must not panic or resurrect.
	cleanup()
	if _, ok := svc.usageRefreshInFlight(account.ID); ok {
		t.Fatal("registry still holds the account after cleanup")
	}
}

func TestQuota01cLastErrorRedactedAndBounded(t *testing.T) {
	secret := "SUPERSECRETVALUE"
	msg := "upstream https://example.invalid/api?key=" + secret + " failed " + strings.Repeat("a", 4000)
	out := usageFreshnessLastError(msg)
	if strings.Contains(out, secret) {
		t.Fatal("last_error leaked a credential query parameter")
	}
	if len(out) > usageFreshnessLastErrorBytes {
		t.Fatalf("last_error is %d bytes, want <= %d", len(out), usageFreshnessLastErrorBytes)
	}

	// The cut must land on a rune boundary, not split a multibyte character.
	wide := strings.Repeat("中", 600)
	wideOut := usageFreshnessLastError(wide)
	if !utf8.ValidString(wideOut) {
		t.Fatal("last_error cut split a UTF-8 rune")
	}
	if len(wideOut) > usageFreshnessLastErrorBytes {
		t.Fatalf("multibyte last_error is %d bytes, want <= %d", len(wideOut), usageFreshnessLastErrorBytes)
	}
	if usageFreshnessLastError("   ") != "" {
		t.Fatal("blank error must normalize to empty")
	}
}

func TestQuota01cFailureCountResetsOnSuccess(t *testing.T) {
	svc := &AccountUsageService{cache: NewUsageCache()}
	account := quota01cAnthropicAccount(9208)
	now := time.Now()

	for i := 0; i < 3; i++ {
		svc.observeUsageOutcome(account.ID, &UsageInfo{Error: "boom"}, nil, now)
	}
	if got := svc.usageObservationFor(account.ID).failureCount; got != 3 {
		t.Fatalf("failure_count = %d, want 3 consecutive failures", got)
	}
	svc.observeUsageOutcome(account.ID, &UsageInfo{UpdatedAt: &now}, nil, now)
	obs := svc.usageObservationFor(account.ID)
	if obs.failureCount != 0 {
		t.Fatalf("failure_count = %d, want reset to 0 after a clean snapshot", obs.failureCount)
	}
	if !obs.lastSuccessAt.Equal(now) {
		t.Fatal("a clean snapshot must advance last_success_at")
	}
}

func TestQuota01cWrapperAttachesEnvelopeAndRecordsAttempt(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 8)}
	svc := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
	account := quota01cAnthropicAccount(9209)
	now := time.Now()
	svc.cache.apiCache.Store(account.ID, &apiUsageCache{response: &ClaudeUsageResponse{}, timestamp: now})

	usage, err := svc.getUsageForAccount(context.Background(), account, false)
	if err != nil || usage == nil {
		t.Fatalf("cached read failed: %v", err)
	}
	if usage.Freshness == nil || usage.Freshness.Status != UsageStatusFresh {
		t.Fatalf("dispatch wrapper did not attach a fresh envelope: %+v", usage.Freshness)
	}
	if svc.usageObservationFor(account.ID).lastAttemptAt.IsZero() {
		t.Fatal("the wrapper must record the attempt")
	}

	// No access token: a forced refresh fails fast without network I/O. The
	// failure must be recorded, and the in-flight flag must already be cleared
	// so the refresh's own response never claims to still be refreshing.
	if _, err := svc.getUsageForAccount(context.Background(), account, true); err == nil {
		t.Fatal("forced refresh should have attempted a fetch and failed")
	}
	if got := svc.usageObservationFor(account.ID).failureCount; got != 1 {
		t.Fatalf("failure_count = %d, want 1 after the failed forced refresh", got)
	}
	if _, ok := svc.usageRefreshInFlight(account.ID); ok {
		t.Fatal("in-flight registry leaked after the refresh returned")
	}
}

func quota01cQuotaInfo(utilization float64) *UsageInfo {
	return &UsageInfo{
		AntigravityQuota: map[string]*AntigravityModelQuota{
			"gemini-3-pro": {Utilization: utilization, ResetTime: "2026-12-05T18:00:00Z"},
		},
		SubscriptionTier: "PRO",
	}
}

func TestQuota01cAntigravityPersistsCleanReading(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 8)}
	svc := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
	account := quota01cAntigravityAccount(9210, nil)

	svc.persistAntigravitySnapshot(context.Background(), account, quota01cQuotaInfo(42))

	select {
	case updates := <-repo.updateExtraCalls:
		payload, ok := updates[extraAntigravityQuotaSnapshot].(string)
		if !ok || payload == "" {
			t.Fatalf("snapshot payload missing: %#v", updates)
		}
		if _, ok := updates[extraAntigravityQuotaSnapshotAt].(string); !ok {
			t.Fatal("sample time must be persisted alongside the snapshot")
		}
		var stored antigravityPersistedQuota
		if err := json.Unmarshal([]byte(payload), &stored); err != nil {
			t.Fatalf("stored snapshot is not valid JSON: %v", err)
		}
		if stored.Quota["gemini-3-pro"] == nil || stored.Quota["gemini-3-pro"].Utilization != 42 {
			t.Fatalf("stored figures wrong: %#v", stored.Quota)
		}
		if stored.Tier != "PRO" {
			t.Fatalf("stored tier = %q, want PRO", stored.Tier)
		}
	default:
		t.Fatal("a clean reading with figures must be persisted")
	}
}

func TestQuota01cAntigravitySkipsUnchangedFigures(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 8)}
	svc := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
	account := quota01cAntigravityAccount(9211, nil)

	svc.persistAntigravitySnapshot(context.Background(), account, quota01cQuotaInfo(42))
	<-repo.updateExtraCalls
	// Same figures, later sample time: must not rewrite.
	svc.persistAntigravitySnapshot(context.Background(), account, quota01cQuotaInfo(42))
	select {
	case extra := <-repo.updateExtraCalls:
		t.Fatalf("unchanged figures were rewritten: %#v", extra)
	default:
	}

	// Changed figures must write again.
	svc.persistAntigravitySnapshot(context.Background(), account, quota01cQuotaInfo(87))
	select {
	case <-repo.updateExtraCalls:
	default:
		t.Fatal("changed figures must be persisted")
	}
}

func TestQuota01cAntigravityNeverPersistsDegradedOrForbidden(t *testing.T) {
	for _, tc := range []struct {
		name string
		info *UsageInfo
	}{
		{"error", &UsageInfo{AntigravityQuota: quota01cQuotaInfo(42).AntigravityQuota, Error: "usage API error: 500"}},
		{"error_code", &UsageInfo{AntigravityQuota: quota01cQuotaInfo(42).AntigravityQuota, ErrorCode: "rate_limited"}},
		{"forbidden", &UsageInfo{AntigravityQuota: quota01cQuotaInfo(42).AntigravityQuota, IsForbidden: true}},
		{"no_figures", &UsageInfo{SubscriptionTier: "PRO"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 4)}
			svc := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
			svc.persistAntigravitySnapshot(context.Background(), quota01cAntigravityAccount(9212, nil), tc.info)
			select {
			case extra := <-repo.updateExtraCalls:
				t.Fatalf("transient/empty state must not overwrite the last good figures: %#v", extra)
			default:
			}
		})
	}
}

func TestQuota01cAntigravityRetainsAcrossRestart(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 8)}
	first := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
	account := quota01cAntigravityAccount(9213, nil)
	first.persistAntigravitySnapshot(context.Background(), account, quota01cQuotaInfo(42))
	updates := <-repo.updateExtraCalls

	// A brand-new process: empty caches, only the stored Extra survives.
	restarted := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
	reloaded := quota01cAntigravityAccount(9213, map[string]any{
		extraAntigravityQuotaSnapshot:   updates[extraAntigravityQuotaSnapshot],
		extraAntigravityQuotaSnapshotAt: updates[extraAntigravityQuotaSnapshotAt],
	})
	degraded := &UsageInfo{Error: "usage API error: 503", UpdatedAt: func() *time.Time { n := time.Now(); return &n }()}
	restarted.retainAntigravityQuotaOnFailure(reloaded, degraded)

	if degraded.AntigravityQuota == nil || degraded.AntigravityQuota["gemini-3-pro"] == nil {
		t.Fatal("restart lost the retained quota figures")
	}
	if got := degraded.AntigravityQuota["gemini-3-pro"].Utilization; got != 42 {
		t.Fatalf("retained utilization = %v, want the last successful 42 (not 0)", got)
	}
	if degraded.Error == "" {
		t.Fatal("retention must not clear the failure")
	}
	if degraded.SubscriptionTier != "PRO" {
		t.Fatalf("retained tier = %q, want PRO", degraded.SubscriptionTier)
	}

	now := time.Now()
	restarted.observeUsageOutcome(reloaded.ID, degraded, nil, now)
	restarted.attachUsageFreshness(reloaded, degraded, nil, now)
	f := degraded.Freshness
	if f.Status != UsageStatusStale {
		t.Fatalf("status = %q, want stale: retained figures plus a failed probe", f.Status)
	}
	if f.LastSuccessAt == nil {
		t.Fatal("the persisted sample time must become last_success_at after a restart")
	}
	if f.LastError == "" {
		t.Fatal("last_error must still report the failure")
	}
}

func TestQuota01cAntigravityRetainFillsOnlyMissing(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 8)}
	svc := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
	account := quota01cAntigravityAccount(9214, nil)
	svc.persistAntigravitySnapshot(context.Background(), account, quota01cQuotaInfo(42))
	<-repo.updateExtraCalls

	// The degraded response already carries a newer figure for one model and a
	// tier; retention must not clobber either.
	fresh := time.Now()
	degraded := &UsageInfo{
		UpdatedAt:        &fresh,
		Error:            "usage API error: 500",
		SubscriptionTier: "ULTRA",
		AntigravityQuota: map[string]*AntigravityModelQuota{
			"gemini-3-pro": {Utilization: 99, ResetTime: "2026-12-05T20:00:00Z"},
		},
	}
	svc.retainAntigravityQuotaOnFailure(account, degraded)

	if got := degraded.AntigravityQuota["gemini-3-pro"].Utilization; got != 99 {
		t.Fatalf("retention overwrote a present figure: %v, want 99", got)
	}
	if degraded.SubscriptionTier != "ULTRA" {
		t.Fatalf("retention overwrote a present tier: %q", degraded.SubscriptionTier)
	}
	if degraded.Error == "" {
		t.Fatal("retention cleared the error")
	}

	// No stored snapshot at all: retention is a no-op, never a zero-fill.
	empty := &AccountUsageService{cache: NewUsageCache()}
	bare := &UsageInfo{Error: "usage API error: 500"}
	empty.retainAntigravityQuotaOnFailure(quota01cAntigravityAccount(9215, nil), bare)
	if bare.AntigravityQuota != nil {
		t.Fatal("retention invented figures with no stored snapshot")
	}
}
