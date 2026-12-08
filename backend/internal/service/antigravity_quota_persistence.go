package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"
)

// QUOTA-01c: Antigravity quota was the only platform whose figures lived purely
// in process memory (antigravityCache), so a restart lost them, and a failed
// probe replaced the cached snapshot with a degraded response carrying no quota
// at all. Both behaviours broke the "failure retains the last successful value,
// marked stale, rather than zero" requirement.
//
// This file persists the quota-bearing part of a successful snapshot into
// Account.Extra and merges it back into a degraded response. It deliberately
// does NOT seed the live cache from storage: a restart must still probe upstream
// rather than serve stored figures as if they were fresh.

// Extra keys for the persisted Antigravity snapshot.
const (
	extraAntigravityQuotaSnapshot   = "antigravity_quota_snapshot"
	extraAntigravityQuotaSnapshotAt = "antigravity_quota_snapshot_at"
)

// antigravityPersistedQuota is the durable part of an Antigravity reading.
// Transient state (Error / ErrorCode / IsForbidden / NeedsVerify / NeedsReauth)
// is intentionally excluded: resurrecting a stale ban or verification flag after
// a restart would be worse than showing no flag at all.
type antigravityPersistedQuota struct {
	Quota      map[string]*AntigravityModelQuota  `json:"quota,omitempty"`
	Groups     []*AntigravityQuotaGroup           `json:"groups,omitempty"`
	Details    map[string]*AntigravityModelDetail `json:"details,omitempty"`
	AICredits  []AICredit                         `json:"ai_credits,omitempty"`
	Tier       string                             `json:"tier,omitempty"`
	TierRaw    string                             `json:"tier_raw,omitempty"`
	Forwarding map[string]string                  `json:"forwarding,omitempty"`
	SampledAt  string                             `json:"sampled_at"`
}

// hasFigures reports whether the snapshot carries anything worth retaining.
func (p *antigravityPersistedQuota) hasFigures() bool {
	if p == nil {
		return false
	}
	return len(p.Quota) > 0 || len(p.Groups) > 0 || len(p.AICredits) > 0
}

// sampledAtTime parses the persisted sample time.
func (p *antigravityPersistedQuota) sampledAtTime() (time.Time, bool) {
	if p == nil || p.SampledAt == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, p.SampledAt)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// newAntigravityPersistedQuota extracts the durable fields from a clean reading.
func newAntigravityPersistedQuota(info *UsageInfo, now time.Time) *antigravityPersistedQuota {
	if info == nil {
		return nil
	}
	return &antigravityPersistedQuota{
		Quota:      info.AntigravityQuota,
		Groups:     info.AntigravityQuotaGroups,
		Details:    info.AntigravityQuotaDetails,
		AICredits:  info.AICredits,
		Tier:       info.SubscriptionTier,
		TierRaw:    info.SubscriptionTierRaw,
		Forwarding: info.ModelForwardingRules,
		SampledAt:  now.UTC().Format(time.RFC3339),
	}
}

// accountExtraUpdater is the narrow surface persistAntigravitySnapshot needs.
type accountExtraUpdater interface {
	UpdateExtra(ctx context.Context, id int64, updates map[string]any) error
}

// persistAntigravitySnapshot stores a successful reading. Writes are bounded by
// the existing cache TTL plus singleflight, and skipped entirely when the
// serialized snapshot is unchanged, so this adds no per-request write amplification.
func (s *AccountUsageService) persistAntigravitySnapshot(ctx context.Context, account *Account, info *UsageInfo) {
	if s == nil || s.accountRepo == nil || account == nil || account.ID <= 0 || info == nil {
		return
	}
	// A repository can satisfy accountExtraUpdater through a promoted method on
	// an embedded interface whose value is nil (test stubs do this); the call
	// then panics inside the promoted wrapper. Persistence is best-effort, so
	// convert such a failure into the same warn-and-return path as a write error.
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("antigravity_quota_snapshot_persist_skipped", "account_id", account.ID, "reason", r)
		}
	}()

	// Only a clean upstream reading is durable. A degraded or forbidden response
	// must never overwrite the last good figures.
	if info.Error != "" || info.ErrorCode != "" || info.IsForbidden {
		return
	}
	snapshot := newAntigravityPersistedQuota(info, time.Now())
	if !snapshot.hasFigures() {
		return
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		slog.Warn("antigravity_quota_snapshot_marshal_failed", "account_id", account.ID, "error", err)
		return
	}
	payload := string(encoded)

	// Change detection compares the figures only: SampledAt advances on every
	// call, so comparing the full payload would rewrite on every refresh.
	digest := antigravityFiguresDigest(snapshot)
	if prev, ok := s.loadAntigravitySnapshot(account); ok && prev.digest == digest {
		return
	}

	updates := map[string]any{
		extraAntigravityQuotaSnapshot:   payload,
		extraAntigravityQuotaSnapshotAt: snapshot.SampledAt,
	}
	updater, ok := s.accountRepo.(accountExtraUpdater)
	if !ok {
		// The narrow surface is missing entirely; treat it like a failed write.
		slog.Warn("antigravity_quota_snapshot_persist_skipped", "account_id", account.ID, "reason", "update-extra unsupported")
		return
	}
	if err := updater.UpdateExtra(ctx, account.ID, updates); err != nil {
		// Persistence is best-effort: the live reading is still returned.
		slog.Warn("antigravity_quota_snapshot_persist_failed", "account_id", account.ID, "error", err)
		return
	}
	if s.cache != nil {
		s.cache.antigravityLastSuccess.Store(account.ID, &cachedAntigravitySnapshot{
			snapshot: snapshot,
			digest:   digest,
		})
	}
}

// cachedAntigravitySnapshot keeps the last good figures and a figures-only digest
// so an unchanged reading is not rewritten just because its sample time moved.
type cachedAntigravitySnapshot struct {
	snapshot *antigravityPersistedQuota
	digest   string
}

// antigravityFiguresDigest serializes the snapshot with the sample time cleared.
func antigravityFiguresDigest(p *antigravityPersistedQuota) string {
	if p == nil {
		return ""
	}
	figures := *p
	figures.SampledAt = ""
	encoded, err := json.Marshal(&figures)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// loadAntigravitySnapshot prefers the process-local copy (written by this
// process, therefore newer than the account row we were handed) and falls back
// to Account.Extra, which is what makes retention survive a restart.
func (s *AccountUsageService) loadAntigravitySnapshot(account *Account) (*cachedAntigravitySnapshot, bool) {
	if account == nil || account.ID <= 0 {
		return nil, false
	}
	if s != nil && s.cache != nil {
		if v, ok := s.cache.antigravityLastSuccess.Load(account.ID); ok {
			if c, ok := v.(*cachedAntigravitySnapshot); ok && c != nil && c.snapshot.hasFigures() {
				return c, true
			}
		}
	}
	raw, ok := account.Extra[extraAntigravityQuotaSnapshot]
	if !ok {
		return nil, false
	}
	payload, ok := raw.(string)
	if !ok || payload == "" {
		return nil, false
	}
	var snapshot antigravityPersistedQuota
	if err := json.Unmarshal([]byte(payload), &snapshot); err != nil {
		slog.Warn("antigravity_quota_snapshot_unmarshal_failed", "account_id", account.ID, "error", err)
		return nil, false
	}
	if !snapshot.hasFigures() {
		return nil, false
	}
	return &cachedAntigravitySnapshot{snapshot: &snapshot, digest: antigravityFiguresDigest(&snapshot)}, true
}

// retainAntigravityQuotaOnFailure merges the last good figures into a degraded
// response, filling only what the degraded response lacks. It never overwrites
// a value the current response already carries, and never clears the error: the
// caller still sees the failure, now alongside retained figures marked stale.
func (s *AccountUsageService) retainAntigravityQuotaOnFailure(account *Account, degraded *UsageInfo) {
	if degraded == nil {
		return
	}
	cached, ok := s.loadAntigravitySnapshot(account)
	if !ok {
		return
	}
	p := cached.snapshot
	if degraded.AntigravityQuota == nil && len(p.Quota) > 0 {
		degraded.AntigravityQuota = p.Quota
	}
	if degraded.AntigravityQuotaGroups == nil && len(p.Groups) > 0 {
		degraded.AntigravityQuotaGroups = p.Groups
	}
	if degraded.AntigravityQuotaDetails == nil && len(p.Details) > 0 {
		degraded.AntigravityQuotaDetails = p.Details
	}
	if degraded.AICredits == nil && len(p.AICredits) > 0 {
		degraded.AICredits = p.AICredits
	}
	if degraded.SubscriptionTier == "" {
		degraded.SubscriptionTier = p.Tier
	}
	if degraded.SubscriptionTierRaw == "" {
		degraded.SubscriptionTierRaw = p.TierRaw
	}
	if degraded.ModelForwardingRules == nil && len(p.Forwarding) > 0 {
		degraded.ModelForwardingRules = p.Forwarding
	}
	// Tell the freshness envelope when the retained reading succeeded, so a
	// failed probe after a restart reports "stale" instead of "never succeeded".
	if t, ok := p.sampledAtTime(); ok {
		s.noteRetainedUsageSuccess(account.ID, t)
	}
}
