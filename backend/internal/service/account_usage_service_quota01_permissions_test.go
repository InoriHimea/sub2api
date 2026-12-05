//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

// QUOTA-01: reading a quota snapshot and triggering upstream collection are
// separate permissions. A read-only scoped key must not be able to refresh; a
// refresh grant implies read access to the snapshot it produces.

type quota01BatchRepo struct {
	*stubQuotaAccountRepo
}

func (r *quota01BatchRepo) GetByIDs(_ context.Context, ids []int64) ([]*Account, error) {
	out := make([]*Account, 0, len(ids))
	for _, id := range ids {
		if a, ok := r.accounts[id]; ok {
			out = append(out, a)
		}
	}
	return out, nil
}

func quota01ScopedContext(action string) context.Context {
	ctx := scopedStatisticsServiceContext(action)
	adminaccess.FromContext(ctx).Policy.Rules[0].Platforms = []string{PlatformAnthropic}
	return ctx
}

func quota01ScopedAccount() *Account {
	return &Account{
		ID:       1,
		Platform: PlatformAnthropic,
		Type:     AccountTypeOAuth,
		GroupIDs: []int64{1},
		Status:   StatusActive,
	}
}

func TestQuota01ReadOnlyKeyCannotForceRefresh(t *testing.T) {
	account := quota01ScopedAccount()
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{1: account}}
	svc := &AccountUsageService{accountRepo: repo, cache: NewUsageCache()}
	svc.cache.apiCache.Store(int64(1), &apiUsageCache{response: &ClaudeUsageResponse{}, timestamp: time.Now()})

	// Plain read stays allowed for a read-only key.
	_, err := svc.getUsageForAccount(quota01ScopedContext("accounts.usage.read"), account, false)
	require.NoError(t, err)

	// Explicit refresh is denied: the read action no longer covers collection.
	_, err = svc.getUsageForAccount(quota01ScopedContext("accounts.usage.read"), account, true)
	require.Equal(t, 404, infraerrors.Code(err))
}

func TestQuota01RefreshKeyCanReadAndForceRefresh(t *testing.T) {
	account := quota01ScopedAccount()
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{1: account}}
	svc := &AccountUsageService{accountRepo: repo, cache: NewUsageCache()}
	svc.cache.apiCache.Store(int64(1), &apiUsageCache{response: &ClaudeUsageResponse{}, timestamp: time.Now()})

	// A refresh grant implies read access to the snapshot it produces.
	_, err := svc.getUsageForAccount(quota01ScopedContext("accounts.usage.refresh"), account, false)
	require.NoError(t, err)

	// The refresh action passes authorization; the fetch then fails on the missing
	// access token, which must NOT be a scope denial.
	_, err = svc.getUsageForAccount(quota01ScopedContext("accounts.usage.refresh"), account, true)
	require.Error(t, err)
	require.NotEqual(t, 404, infraerrors.Code(err))
}

func TestQuota01BatchForceRequiresRefreshAction(t *testing.T) {
	account := quota01ScopedAccount()
	repo := &quota01BatchRepo{stubQuotaAccountRepo: &stubQuotaAccountRepo{accounts: map[int64]*Account{1: account}}}
	svc := &AccountUsageService{accountRepo: repo, cache: NewUsageCache()}

	_, _, err := svc.GetUsageBatch(quota01ScopedContext("accounts.usage.read"), []int64{1}, true)
	require.Equal(t, 404, infraerrors.Code(err))

	_, _, err = svc.GetUsageBatch(quota01ScopedContext("accounts.usage.read"), []int64{1}, false)
	require.NoError(t, err)

	_, _, err = svc.GetUsageBatch(quota01ScopedContext("accounts.usage.refresh"), []int64{1}, true)
	require.NotEqual(t, 404, infraerrors.Code(err))
}
