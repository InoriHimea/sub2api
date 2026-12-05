package service

import (
	"strings"
	"time"
	"unicode/utf8"
)

// QUOTA-01c: one freshness envelope for every platform.
//
// Before this, each collector carried its own timestamps (Grok had five fields,
// Antigravity had none outside UpdatedAt) so a consumer could not tell a fresh
// upstream reading from a retained snapshot served after a failed probe. The
// envelope below is derived centrally from the snapshot plus process-local
// observation bookkeeping; it does not change any collection, caching,
// authorization or failure-retention behaviour.
//
// Honesty rules:
//   - last_success_at is the last time a snapshot was produced without a reported
//     error. It is NOT "now" on a degraded response.
//   - fresh_until is only set when the platform has a real upstream cache TTL.
//     Header-sampled and estimated snapshots have no expiry contract, so the
//     field is omitted and consumers must judge age from last_success_at.
//   - failure_count / last_attempt_at are observed by THIS PROCESS only and are
//     not persisted; a restart resets them. They are never presented as history.
//   - refresh_in_flight means an explicit refresh (force=true) is executing for
//     this account right now. It is observational and does not gate anything.

// Freshness status values.
const (
	// UsageStatusFresh: a snapshot exists, no error was reported, and it is
	// inside the platform's upstream cache TTL (when one is defined).
	UsageStatusFresh = "fresh"
	// UsageStatusStale: the last attempt failed or the snapshot outlived its
	// TTL, but an earlier successful value is retained and still served.
	UsageStatusStale = "stale"
	// UsageStatusUnknown: no successful snapshot has ever been observed.
	UsageStatusUnknown = "unknown"
	// UsageStatusEstimated: figures are computed locally, not read from an
	// upstream quota API (Gemini has no upstream quota endpoint).
	UsageStatusEstimated = "estimated"
)

// Freshness provenance values.
const (
	UsageSourceUpstreamAPI    = "upstream_api"
	UsageSourcePassiveHeaders = "passive_headers"
	UsageSourceLocalEstimate  = "local_estimate"
)

// usageFreshnessLastErrorBytes bounds last_error to the established safe
// upstream message budget (1024 UTF-8 bytes, cut on a rune boundary).
const usageFreshnessLastErrorBytes = 1024

// UsageFreshness is the unified quota freshness envelope exposed on UsageInfo.
type UsageFreshness struct {
	Status           string     `json:"status"`
	Source           string     `json:"source,omitempty"`
	LastSuccessAt    *time.Time `json:"last_success_at,omitempty"`
	LastAttemptAt    *time.Time `json:"last_attempt_at,omitempty"`
	FreshUntil       *time.Time `json:"fresh_until,omitempty"`
	AgeSeconds       int        `json:"age_seconds,omitempty"`
	FailureCount     int        `json:"failure_count,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	RefreshInFlight  bool       `json:"refresh_in_flight,omitempty"`
	RefreshStartedAt *time.Time `json:"refresh_started_at,omitempty"`
}

// usageObservation is process-local bookkeeping for one account. It records what
// this process actually saw, so a degraded response can still report the last
// successful reading instead of pretending the failure moment is a success.
type usageObservation struct {
	lastSuccessAt time.Time
	lastAttemptAt time.Time
	failureCount  int
}

// usageRefreshState marks an in-flight explicit refresh.
type usageRefreshState struct {
	startedAt time.Time
}

// markUsageRefresh records an explicit refresh for the account and returns the
// cleanup func. The registry is observational only: it never blocks, merges or
// rejects a request, so concurrency stays bounded by the existing singleflight.
func (s *AccountUsageService) markUsageRefresh(accountID int64) func() {
	if s == nil || s.cache == nil || accountID <= 0 {
		return func() {}
	}
	s.cache.refreshInFlight.Store(accountID, &usageRefreshState{startedAt: time.Now()})
	return func() { s.cache.refreshInFlight.Delete(accountID) }
}

// usageRefreshInFlight reports whether an explicit refresh is running.
func (s *AccountUsageService) usageRefreshInFlight(accountID int64) (time.Time, bool) {
	if s == nil || s.cache == nil || accountID <= 0 {
		return time.Time{}, false
	}
	v, ok := s.cache.refreshInFlight.Load(accountID)
	if !ok {
		return time.Time{}, false
	}
	state, ok := v.(*usageRefreshState)
	if !ok || state == nil {
		return time.Time{}, false
	}
	return state.startedAt, true
}

// observeUsageOutcome records the attempt and whether it produced a clean
// snapshot. A nil info or a reported error counts as a failure; the consecutive
// counter resets on the next clean snapshot.
func (s *AccountUsageService) observeUsageOutcome(accountID int64, info *UsageInfo, err error, now time.Time) {
	if s == nil || s.cache == nil || accountID <= 0 {
		return
	}
	clean := err == nil && info != nil && info.Error == ""
	var prev usageObservation
	if v, ok := s.cache.usageObservations.Load(accountID); ok {
		if p, ok := v.(*usageObservation); ok && p != nil {
			prev = *p
		}
	}
	next := usageObservation{lastAttemptAt: now, lastSuccessAt: prev.lastSuccessAt}
	if clean {
		next.lastSuccessAt = now
		next.failureCount = 0
	} else {
		next.failureCount = prev.failureCount + 1
	}
	s.cache.usageObservations.Store(accountID, &next)
}

// usageObservationFor reads the bookkeeping without mutating it.
func (s *AccountUsageService) usageObservationFor(accountID int64) usageObservation {
	if s == nil || s.cache == nil || accountID <= 0 {
		return usageObservation{}
	}
	if v, ok := s.cache.usageObservations.Load(accountID); ok {
		if p, ok := v.(*usageObservation); ok && p != nil {
			return *p
		}
	}
	return usageObservation{}
}

// usageFreshnessSource classifies where the figures came from.
func usageFreshnessSource(account *Account, info *UsageInfo) string {
	if account != nil && account.Platform == PlatformGemini {
		return UsageSourceLocalEstimate
	}
	if info != nil && info.Source == "passive" {
		return UsageSourcePassiveHeaders
	}
	if account == nil {
		return UsageSourcePassiveHeaders
	}
	switch account.Platform {
	case PlatformAntigravity, PlatformOpenAI:
		return UsageSourceUpstreamAPI
	case PlatformGrok:
		// Grok figures are sampled from response headers; the optional billing
		// probe enriches them but the snapshot itself is header-driven.
		return UsageSourcePassiveHeaders
	}
	if account.CanGetUsage() {
		return UsageSourceUpstreamAPI
	}
	return UsageSourcePassiveHeaders
}

// usageFreshnessTTL returns the platform's real upstream cache TTL, or 0 when
// the snapshot has no expiry contract (header-sampled / locally estimated).
func usageFreshnessTTL(account *Account, info *UsageInfo, source string) time.Duration {
	// Only an upstream-API reading carries a cache TTL. A header-sampled or
	// locally estimated snapshot must not be judged against the active-probe
	// cache window, or a good passive sample would look stale after 3 minutes.
	if account == nil || source != UsageSourceUpstreamAPI {
		return 0
	}
	switch account.Platform {
	case PlatformAntigravity:
		return antigravityCacheTTL(info)
	case PlatformOpenAI:
		return openAIProbeCacheTTL
	}
	if account.CanGetUsage() {
		return apiCacheTTL
	}
	return 0
}

// usageFreshnessLastError bounds and redacts the reported error. It reuses the
// existing upstream-message sanitizer so credentials in query strings never
// reach the envelope.
func usageFreshnessLastError(msg string) string {
	msg = strings.TrimSpace(sanitizeUpstreamErrorMessage(msg))
	if msg == "" {
		return ""
	}
	if len(msg) <= usageFreshnessLastErrorBytes {
		return msg
	}
	cut := usageFreshnessLastErrorBytes
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return strings.TrimSpace(msg[:cut])
}

// attachUsageFreshness derives and sets the envelope. It is safe to call with a
// nil info (no-op) and never overwrites an envelope a collector already set.
func (s *AccountUsageService) attachUsageFreshness(account *Account, info *UsageInfo, err error, now time.Time) {
	if info == nil || info.Freshness != nil {
		return
	}
	var accountID int64
	if account != nil {
		accountID = account.ID
	}
	obs := s.usageObservationFor(accountID)
	source := usageFreshnessSource(account, info)
	ttl := usageFreshnessTTL(account, info, source)

	// Prefer the observed last success. Fall back to the snapshot's own
	// UpdatedAt for passive reads of a stored sample, where this process may
	// never have run a collection itself.
	lastSuccess := obs.lastSuccessAt
	if lastSuccess.IsZero() && info.Error == "" && info.UpdatedAt != nil {
		lastSuccess = *info.UpdatedAt
	}

	f := &UsageFreshness{Source: source, FailureCount: obs.failureCount}
	if !lastSuccess.IsZero() {
		t := lastSuccess.UTC()
		f.LastSuccessAt = &t
		age := int(now.Sub(lastSuccess).Seconds())
		if age < 0 {
			age = 0
		}
		f.AgeSeconds = age
		if ttl > 0 {
			until := lastSuccess.Add(ttl).UTC()
			f.FreshUntil = &until
		}
	}
	if !obs.lastAttemptAt.IsZero() {
		t := obs.lastAttemptAt.UTC()
		f.LastAttemptAt = &t
	}

	failed := err != nil || info.Error != ""
	switch {
	case source == UsageSourceLocalEstimate:
		f.Status = UsageStatusEstimated
	case failed && lastSuccess.IsZero():
		f.Status = UsageStatusUnknown
	case failed:
		f.Status = UsageStatusStale
	case lastSuccess.IsZero():
		f.Status = UsageStatusUnknown
	case ttl > 0 && now.Sub(lastSuccess) > ttl:
		f.Status = UsageStatusStale
	default:
		f.Status = UsageStatusFresh
	}

	if failed {
		msg := info.Error
		if msg == "" && err != nil {
			msg = err.Error()
		}
		f.LastError = usageFreshnessLastError(msg)
	}
	if started, ok := s.usageRefreshInFlight(accountID); ok {
		f.RefreshInFlight = true
		t := started.UTC()
		f.RefreshStartedAt = &t
	}
	info.Freshness = f
}

// noteRetainedUsageSuccess records a success time recovered from a persisted
// snapshot, so a failed probe after a restart can report the retained reading as
// stale rather than never-succeeded. It only ever moves the timestamp forward.
func (s *AccountUsageService) noteRetainedUsageSuccess(accountID int64, t time.Time) {
	if s == nil || s.cache == nil || accountID <= 0 || t.IsZero() {
		return
	}
	var prev usageObservation
	if v, ok := s.cache.usageObservations.Load(accountID); ok {
		if p, ok := v.(*usageObservation); ok && p != nil {
			prev = *p
		}
	}
	if !prev.lastSuccessAt.IsZero() && !t.After(prev.lastSuccessAt) {
		return
	}
	prev.lastSuccessAt = t
	s.cache.usageObservations.Store(accountID, &prev)
}
