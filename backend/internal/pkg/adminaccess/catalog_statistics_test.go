package adminaccess

import "testing"

func TestStatisticsAndOpenAIPermissions(t *testing.T) {
	for action, routes := range map[string][]string{
		"accounts.stats.read":    {"GET /accounts/:id/today-stats", "POST /accounts/today-stats/batch", "GET /accounts/:id/stats"},
		"accounts.usage.read":    {"POST /accounts/usage/batch", "GET /accounts/:id/usage"},
		"accounts.usage.refresh": {"POST /accounts/usage/batch", "GET /accounts/:id/usage"},
		// QUOTA-01 (2026-12-05): refresh is a separate action. The assertion here
		// previously let openai.quota.read enter POST .../quota/refresh; it is
		// intentionally replaced because a read-only key must not trigger upstream
		// collection. The pre-change catalog did allow that route.
		"openai.quota.read":       {"GET /openai/accounts/:id/quota"},
		"openai.quota.refresh":    {"POST /openai/accounts/:id/quota/refresh"},
		"openai.quota.reset":      {"POST /openai/accounts/:id/reset-quota"},
		"openai.referrals.read":   {"POST /openai/accounts/:id/referrals/refresh"},
		"openai.referrals.invite": {"POST /openai/accounts/:id/referrals/invite"},
	} {
		p := Policy{Rules: []Rule{{Permissions: []string{action}, GroupIDs: []int64{1}, AccountTypes: []string{"oauth"}}}}
		if err := ValidatePolicy(p); err != nil {
			t.Errorf("%s: %v", action, err)
		}
		for _, route := range routes {
			var method, path string
			for i, c := range route {
				if c == ' ' {
					method, path = route[:i], route[i+1:]
					break
				}
			}
			if !RouteAllowed(p, method, "/api/v1/admin"+path) {
				t.Errorf("%s 无法进入 %s", action, route)
			}
		}
	}

	// A read-only OpenAI quota key must not enter the mutating refresh route.
	readOnly := Policy{Rules: []Rule{{Permissions: []string{"openai.quota.read"}, GroupIDs: []int64{1}, AccountTypes: []string{"oauth"}}}}
	if RouteAllowed(readOnly, "POST", "/api/v1/admin/openai/accounts/:id/quota/refresh") {
		t.Error("openai.quota.read 不应进入主动刷新路由")
	}
}
