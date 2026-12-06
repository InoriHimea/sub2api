//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
)

// QUOTA-01e: end-to-end A->B acceptance over a REAL HTTP upstream.
//
// The 01a/01c cases exercise the cache and service seams with stubbed fetchers,
// so they prove "the success cache entry was invalidated" but never proved that
// an explicit refresh actually reaches the upstream over HTTP and brings back the
// new figure. These cases drive the whole chain:
//
//	httptest upstream -> antigravity.Client -> FetchQuota -> AccountUsageService
//	-> freshness envelope
//
// and measure the propagation delay of each hop. No production code is changed,
// no credential is read and no model request is made: the upstream is a local
// mock and the account carries synthetic tokens only.

const (
	quota01eModel     = "gemini-3-flash"
	quota01eResetTime = "2027-11-20T09:00:00Z"
)

// quota01eUpstream is a mock Antigravity endpoint whose remaining fraction can be
// switched from A to B while the service is running. hits counts only the
// quota-bearing fetchAvailableModels call, so cache hits are observable as "no
// additional upstream request".
type quota01eUpstream struct {
	server *httptest.Server
	milli  atomic.Int64 // remainingFraction * 1000
	hits   atomic.Int64
	fail   atomic.Bool

	hold    bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newQuota01eUpstream(t *testing.T, remaining float64, hold bool) *quota01eUpstream {
	t.Helper()
	u := &quota01eUpstream{
		hold:    hold,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	u.milli.Store(int64(remaining * 1000))

	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1internal:fetchAvailableModels":
			n := u.hits.Add(1)
			if u.hold {
				if n == 1 {
					u.once.Do(func() { close(u.entered) })
				}
				<-u.release // hold the leader so concurrent callers must join its flight
			}
			if u.fail.Load() {
				http.Error(w, `{"error":"upstream unavailable"}`, http.StatusInternalServerError)
				return
			}
			remainingText := strconv.FormatFloat(float64(u.milli.Load())/1000, 'f', -1, 64)
			_, _ = w.Write([]byte(`{"models":{"` + quota01eModel + `":{"quotaInfo":{"remainingFraction":` +
				remainingText + `,"resetTime":"` + quota01eResetTime + `"}}}}`))
		case "/v1internal:retrieveUserQuotaSummary":
			remainingText := strconv.FormatFloat(float64(u.milli.Load())/1000, 'f', -1, 64)
			_, _ = w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":` +
				remainingText + `,"resetTime":"` + quota01eResetTime + `"}]}]}`))
		case "/v1internal:loadCodeAssist":
			_, _ = w.Write([]byte(`{"paidTier":{"id":"g1-pro-tier"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(u.server.Close)

	// Same injection seam the existing fetcher tests use: point the package-level
	// base URLs at the mock and restore them afterwards.
	oldBaseURLs := append([]string(nil), antigravity.BaseURLs...)
	oldAvailability := antigravity.DefaultURLAvailability
	t.Cleanup(func() {
		antigravity.BaseURLs = oldBaseURLs
		antigravity.DefaultURLAvailability = oldAvailability
	})
	antigravity.BaseURLs = []string{u.server.URL}
	antigravity.DefaultURLAvailability = antigravity.NewURLAvailability(time.Minute)
	return u
}

func (u *quota01eUpstream) setRemaining(v float64) { u.milli.Store(int64(v * 1000)) }

func newQuota01eService(repo AccountRepository) *AccountUsageService {
	return &AccountUsageService{
		cache:                   NewUsageCache(),
		accountRepo:             repo,
		antigravityQuotaFetcher: NewAntigravityQuotaFetcher(nil, &config.Config{}),
	}
}

func quota01eAccount(id int64) *Account {
	return &Account{
		ID:       id,
		Platform: PlatformAntigravity,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Extra:    map[string]any{},
		Credentials: map[string]any{
			"access_token": "synthetic-quota01e-token",
			"project_id":   "synthetic-quota01e-project",
		},
	}
}

func quota01eUtilization(t *testing.T, info *UsageInfo) float64 {
	t.Helper()
	if info == nil {
		t.Fatal("no usage returned")
	}
	q := info.AntigravityQuota[quota01eModel]
	if q == nil {
		t.Fatalf("model %s missing from the quota map: %#v", quota01eModel, info.AntigravityQuota)
	}
	return q.Utilization
}

// TestQuota01eEndToEndAtoBPropagationOverHTTP is the acceptance item "A->B refresh
// propagates end-to-end": a passive read inside the TTL must not contact the
// upstream, an explicit refresh must really reach it, and the new figure must
// arrive with an advanced last_success_at.
func TestQuota01eEndToEndAtoBPropagationOverHTTP(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 32)}
	svc := newQuota01eService(repo)
	up := newQuota01eUpstream(t, 0.75, false) // A: 75% remaining -> 25% used
	account := quota01eAccount(9301)
	ctx := context.Background()

	start := time.Now()
	first, err := svc.getUsageForAccount(ctx, account, false)
	if err != nil {
		t.Fatalf("first read failed: %v", err)
	}
	firstHop := time.Since(start)
	if got := quota01eUtilization(t, first); got != 25 {
		t.Fatalf("A utilization = %v, want 25", got)
	}
	if got := up.hits.Load(); got != 1 {
		t.Fatalf("first read made %d upstream calls, want 1", got)
	}
	if first.Freshness == nil || first.Freshness.Status != UsageStatusFresh {
		t.Fatalf("first reading is not fresh: %#v", first.Freshness)
	}
	if first.Freshness.Source != UsageSourceUpstreamAPI {
		t.Fatalf("source = %q, want upstream_api", first.Freshness.Source)
	}
	successA := first.Freshness.LastSuccessAt
	if successA == nil {
		t.Fatal("a clean upstream reading must record last_success_at")
	}

	// A second passive read inside the TTL is served from cache: zero upstream calls.
	second, err := svc.getUsageForAccount(ctx, account, false)
	if err != nil {
		t.Fatalf("cached read failed: %v", err)
	}
	if got := up.hits.Load(); got != 1 {
		t.Fatalf("a passive read inside the TTL hit the upstream %d times, want 1 total", got)
	}
	if got := quota01eUtilization(t, second); got != 25 {
		t.Fatalf("cached read utilization = %v, want the cached 25", got)
	}

	// The upstream figure changes to B. A passive read must still show A: this is
	// exactly the "collection is fresh but the display is not" delay the feature
	// is about, and it must not silently contact the upstream on its own.
	up.setRemaining(0.25) // B: 25% remaining -> 75% used
	third, err := svc.getUsageForAccount(ctx, account, false)
	if err != nil {
		t.Fatalf("read after upstream change failed: %v", err)
	}
	if got := quota01eUtilization(t, third); got != 25 {
		t.Fatalf("passive read after the upstream changed = %v, want the still-cached 25", got)
	}
	if got := up.hits.Load(); got != 1 {
		t.Fatalf("passive reads contacted the upstream %d times, want 1 total", got)
	}

	// An explicit refresh must bypass the success cache and really fetch B.
	refreshStart := time.Now()
	fourth, err := svc.getUsageForAccount(ctx, account, true)
	if err != nil {
		t.Fatalf("forced refresh failed: %v", err)
	}
	refreshHop := time.Since(refreshStart)
	if got := up.hits.Load(); got != 2 {
		t.Fatalf("forced refresh made %d total upstream calls, want 2 (it must reach the upstream)", got)
	}
	if got := quota01eUtilization(t, fourth); got != 75 {
		t.Fatalf("B did not propagate end-to-end: utilization = %v, want 75", got)
	}
	if fourth.Freshness == nil || fourth.Freshness.Status != UsageStatusFresh {
		t.Fatalf("refreshed reading is not fresh: %#v", fourth.Freshness)
	}
	if fourth.Freshness.LastSuccessAt == nil || !fourth.Freshness.LastSuccessAt.After(*successA) {
		t.Fatalf("last_success_at did not advance: %v -> %v", successA, fourth.Freshness.LastSuccessAt)
	}
	if fourth.Freshness.FailureCount != 0 {
		t.Fatalf("a successful refresh reported %d failures", fourth.Freshness.FailureCount)
	}

	// The refreshed figure is now the cached one, again without extra upstream calls.
	fifth, err := svc.getUsageForAccount(ctx, account, false)
	if err != nil {
		t.Fatalf("read after refresh failed: %v", err)
	}
	if got := quota01eUtilization(t, fifth); got != 75 {
		t.Fatalf("post-refresh cached utilization = %v, want 75", got)
	}
	if got := up.hits.Load(); got != 2 {
		t.Fatalf("post-refresh passive read hit the upstream %d times, want 2 total", got)
	}

	t.Logf("QUOTA-01e measured hops: first upstream read=%s, forced A->B refresh=%s, total upstream calls=%d",
		firstHop.Round(time.Microsecond), refreshHop.Round(time.Microsecond), up.hits.Load())
}

// TestQuota01eConcurrentForcedRefreshHitsUpstreamOnce proves the bounded-refresh
// acceptance over HTTP: concurrent explicit refreshes for one account collapse
// into a single upstream request.
func TestQuota01eConcurrentForcedRefreshHitsUpstreamOnce(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 64)}
	svc := newQuota01eService(repo)
	up := newQuota01eUpstream(t, 0.5, true) // hold the leader inside the HTTP handler
	account := quota01eAccount(9302)

	const callers = 8
	var wg sync.WaitGroup
	utilizations := make(chan float64, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			info, err := svc.getUsageForAccount(context.Background(), account, true)
			if err != nil {
				t.Errorf("concurrent forced refresh failed: %v", err)
				return
			}
			q := info.AntigravityQuota[quota01eModel]
			if q == nil {
				t.Errorf("concurrent caller got no quota for %s", quota01eModel)
				return
			}
			utilizations <- q.Utilization
		}()
	}

	<-up.entered // the leader is parked in the upstream handler
	// Let the remaining callers reach the shared flight. The final assertion runs
	// only after every caller returned, so a caller that started its own flight
	// late would still be caught as a second upstream call.
	time.Sleep(250 * time.Millisecond)
	close(up.release)
	wg.Wait()
	close(utilizations)

	if got := up.hits.Load(); got != 1 {
		t.Fatalf("concurrent explicit refreshes made %d upstream calls, want 1", got)
	}
	count := 0
	for u := range utilizations {
		count++
		if u != 50 {
			t.Fatalf("caller received utilization %v, want the shared 50", u)
		}
	}
	if count != callers {
		t.Fatalf("only %d of %d callers received the shared result", count, callers)
	}
}

// TestQuota01eUpstreamFailureRetainsLastGoodOverHTTP proves the failure contract
// end-to-end: a real upstream failure keeps the last successful figures, marks
// them stale, and never advances last_success_at to the failure moment.
func TestQuota01eUpstreamFailureRetainsLastGoodOverHTTP(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 32)}
	svc := newQuota01eService(repo)
	up := newQuota01eUpstream(t, 0.75, false)
	account := quota01eAccount(9303)
	ctx := context.Background()

	good, err := svc.getUsageForAccount(ctx, account, true)
	if err != nil {
		t.Fatalf("initial refresh failed: %v", err)
	}
	if got := quota01eUtilization(t, good); got != 25 {
		t.Fatalf("initial utilization = %v, want 25", got)
	}
	successAt := *good.Freshness.LastSuccessAt

	up.fail.Store(true)
	degraded, err := svc.getUsageForAccount(ctx, account, true)
	if err != nil {
		t.Fatalf("a failed probe must still return a degraded snapshot, got error: %v", err)
	}
	if degraded.Error == "" {
		t.Fatal("the failure must stay visible to the caller")
	}
	if got := quota01eUtilization(t, degraded); got != 25 {
		t.Fatalf("retained utilization = %v, want the last successful 25 (never zeroed)", got)
	}
	f := degraded.Freshness
	if f == nil {
		t.Fatal("no freshness envelope on the degraded response")
	}
	if f.Status != UsageStatusStale {
		t.Fatalf("status = %q, want stale (a retained success exists)", f.Status)
	}
	if f.LastSuccessAt == nil || !f.LastSuccessAt.Equal(successAt) {
		t.Fatalf("last_success_at = %v, want the earlier success %v, not the failure moment", f.LastSuccessAt, successAt)
	}
	if f.FailureCount != 1 {
		t.Fatalf("failure_count = %d, want 1", f.FailureCount)
	}
	if f.LastError == "" {
		t.Fatal("last_error must surface the failure")
	}

	// Recovery over the same real chain: the next successful refresh is fresh again
	// and the failure counter resets.
	up.fail.Store(false)
	up.setRemaining(0.25)
	recovered, err := svc.getUsageForAccount(ctx, account, true)
	if err != nil {
		t.Fatalf("recovery refresh failed: %v", err)
	}
	if got := quota01eUtilization(t, recovered); got != 75 {
		t.Fatalf("recovered utilization = %v, want 75", got)
	}
	if recovered.Freshness.Status != UsageStatusFresh || recovered.Freshness.FailureCount != 0 {
		t.Fatalf("recovery did not clear the failure state: %#v", recovered.Freshness)
	}
	if !recovered.Freshness.LastSuccessAt.After(successAt) {
		t.Fatal("recovery must advance last_success_at")
	}
}

// TestQuota01eCleanReadingIsPersistedOverHTTP proves the durable side of the chain
// really runs: a clean upstream reading reached through HTTP writes the snapshot
// into the account's Extra via the wired repository (no migration needed).
func TestQuota01eCleanReadingIsPersistedOverHTTP(t *testing.T) {
	repo := &snapshotUpdateAccountRepo{updateExtraCalls: make(chan map[string]any, 32)}
	svc := newQuota01eService(repo)
	up := newQuota01eUpstream(t, 0.75, false)
	account := quota01eAccount(9304)

	if _, err := svc.getUsageForAccount(context.Background(), account, true); err != nil {
		t.Fatalf("refresh failed: %v", err)
	}

	select {
	case updates := <-repo.updateExtraCalls:
		payload, ok := updates[extraAntigravityQuotaSnapshot].(string)
		if !ok || payload == "" {
			t.Fatalf("no durable snapshot payload written: %#v", updates)
		}
		if _, ok := updates[extraAntigravityQuotaSnapshotAt]; !ok {
			t.Fatal("the snapshot sample time was not persisted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a clean upstream reading did not persist a snapshot through the wired repository")
	}

	// An unchanged reading must not rewrite the row (figures-only digest).
	if _, err := svc.getUsageForAccount(context.Background(), account, true); err != nil {
		t.Fatalf("second refresh failed: %v", err)
	}
	select {
	case extra := <-repo.updateExtraCalls:
		t.Fatalf("an unchanged reading rewrote the snapshot: %#v", extra)
	case <-time.After(200 * time.Millisecond):
	}

	// A degraded reading must never overwrite the last good figures.
	up.fail.Store(true)
	if _, err := svc.getUsageForAccount(context.Background(), account, true); err != nil {
		t.Fatalf("failed probe returned an error: %v", err)
	}
	select {
	case extra := <-repo.updateExtraCalls:
		t.Fatalf("a degraded reading overwrote the durable snapshot: %#v", extra)
	case <-time.After(200 * time.Millisecond):
	}
}
