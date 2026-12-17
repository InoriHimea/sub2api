package service

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	OpenAIAutoResetCreditEnabledExtraKey     = "auto_reset_credit_enabled"
	OpenAIAutoResetCredit5hThresholdExtraKey = "auto_reset_credit_5h_threshold"
	OpenAIAutoResetCredit7dThresholdExtraKey = "auto_reset_credit_7d_threshold"
	OpenAIAutoResetCredit5hDisabledExtraKey  = "auto_reset_credit_5h_disabled"
	OpenAIAutoResetCredit7dDisabledExtraKey  = "auto_reset_credit_7d_disabled"
	OpenAIAutoResetCreditExpireHoursExtraKey = "auto_reset_credit_expire_hours"
	OpenAIAutoResetCreditStateExtraKey       = "codex_auto_reset_credit_state"

	openAIAutoResetCreditDefaultThreshold = 1.0
	openAIAutoResetCreditMinimumThreshold = 0.001

	openAIAutoResetCreditDefaultExpireHours = 0.0
	openAIAutoResetCreditMaximumExpireHours = 8760.0
)

// OpenAIAutoResetCreditConfig 是账号级自动用卡配置。阈值采用 0-1 比例，
// 避免后端调度与前端百分比展示混用同一数值语义。
type OpenAIAutoResetCreditConfig struct {
	Enabled     bool
	Threshold5h float64
	Threshold7d float64
	Disabled5h  bool
	Disabled7d  bool
	// ExpireHours 为 0 时关闭临期驱动兑换；大于 0 时，最早到期的可用卡若在该
	// 小时数内到期，即使利用率未达阈值也触发一次兑换（RESET-01b）。
	ExpireHours float64
}

// ResolveOpenAIAutoResetCreditConfig 只接受 OpenAI OAuth 母账号；历史账号未配置时
// 始终保持关闭，防止升级后产生意外消费。
func ResolveOpenAIAutoResetCreditConfig(account *Account) OpenAIAutoResetCreditConfig {
	config := OpenAIAutoResetCreditConfig{
		Threshold5h: openAIAutoResetCreditDefaultThreshold,
		Threshold7d: openAIAutoResetCreditDefaultThreshold,
	}
	if !isOpenAIAutoResetCreditAccount(account) || account.Extra == nil {
		return config
	}
	config.Enabled = resolveAccountExtraBool(account.Extra, OpenAIAutoResetCreditEnabledExtraKey)
	config.Disabled5h = resolveAccountExtraBool(account.Extra, OpenAIAutoResetCredit5hDisabledExtraKey)
	config.Disabled7d = resolveAccountExtraBool(account.Extra, OpenAIAutoResetCredit7dDisabledExtraKey)
	if value, ok := resolveAccountExtraNumber(account.Extra, OpenAIAutoResetCredit5hThresholdExtraKey); ok && isValidOpenAIAutoResetThreshold(value) {
		config.Threshold5h = value
	}
	if value, ok := resolveAccountExtraNumber(account.Extra, OpenAIAutoResetCredit7dThresholdExtraKey); ok && isValidOpenAIAutoResetThreshold(value) {
		config.Threshold7d = value
	}
	// RESET-01a 历史账号：显式 0 阈值等价于禁用该窗口，与 v0.2.29 的 *_disabled
	// 窗口选择标志统一到同一禁用语义。
	if config.Threshold5h <= 0 {
		config.Disabled5h = true
	}
	if config.Threshold7d <= 0 {
		config.Disabled7d = true
	}
	if value, ok := resolveAccountExtraNumber(account.Extra, OpenAIAutoResetCreditExpireHoursExtraKey); ok && isValidOpenAIAutoResetExpireHours(value) {
		config.ExpireHours = value
	}
	return config
}

func isOpenAIAutoResetCreditAccount(account *Account) bool {
	return account != nil && account.Platform == PlatformOpenAI && account.Type == AccountTypeOAuth && !account.IsShadow()
}

// normalizeOpenAIAutoResetCreditExtra 校验管理请求中的配置并剥离服务运行态。
// enabled=true 时补齐两个 100% 默认阈值；未配置条件的旧账号默认启用两个窗口；
// 显式 0 阈值（RESET-01a）与 *_disabled（v0.2.29）均表示禁用该窗口，不被默认值
// 覆盖；关闭时保留已设置阈值，方便再次开启。临期小时数缺省为 0（关闭）。
func normalizeOpenAIAutoResetCreditExtra(platform, accountType string, isShadow bool, extra map[string]any) (map[string]any, error) {
	if extra == nil {
		return nil, nil
	}
	normalized := cloneOpenAIAutoResetExtra(extra)
	delete(normalized, OpenAIAutoResetCreditStateExtraKey)

	_, hasEnabled := normalized[OpenAIAutoResetCreditEnabledExtraKey]
	_, has5h := normalized[OpenAIAutoResetCredit5hThresholdExtraKey]
	_, has7d := normalized[OpenAIAutoResetCredit7dThresholdExtraKey]
	_, hasDisabled5h := normalized[OpenAIAutoResetCredit5hDisabledExtraKey]
	_, hasDisabled7d := normalized[OpenAIAutoResetCredit7dDisabledExtraKey]
	_, hasExpire := normalized[OpenAIAutoResetCreditExpireHoursExtraKey]
	if !hasEnabled && !has5h && !has7d && !hasDisabled5h && !hasDisabled7d && !hasExpire {
		return normalized, nil
	}
	if platform != PlatformOpenAI || accountType != AccountTypeOAuth || isShadow {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_ACCOUNT_INVALID", "automatic reset credits are only supported for OpenAI OAuth parent accounts")
	}

	enabled := false
	if hasEnabled {
		value, ok := normalized[OpenAIAutoResetCreditEnabledExtraKey].(bool)
		if !ok {
			return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_ENABLED_INVALID", "auto_reset_credit_enabled must be a boolean")
		}
		enabled = value
	}
	for _, key := range []string{
		OpenAIAutoResetCredit5hDisabledExtraKey,
		OpenAIAutoResetCredit7dDisabledExtraKey,
	} {
		if value, ok := normalized[key]; ok {
			if _, valid := value.(bool); !valid {
				return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_CONDITION_INVALID", "%s must be a boolean", key)
			}
		}
	}
	for _, key := range []string{
		OpenAIAutoResetCredit5hThresholdExtraKey,
		OpenAIAutoResetCredit7dThresholdExtraKey,
	} {
		raw, ok := normalized[key]
		if !ok {
			if enabled {
				normalized[key] = openAIAutoResetCreditDefaultThreshold
			}
			continue
		}
		value, valid := parseOpenAIAutoResetThreshold(raw)
		if !valid || !isValidOpenAIAutoResetThreshold(value) {
			return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_THRESHOLD_INVALID", "%s must be 0 (window disabled) or between 0.001 and 1.0", key)
		}
		normalized[key] = value
	}
	if enabled {
		disabled5h := normalized[OpenAIAutoResetCredit5hDisabledExtraKey] == true
		disabled7d := normalized[OpenAIAutoResetCredit7dDisabledExtraKey] == true
		if value, ok := normalized[OpenAIAutoResetCredit5hThresholdExtraKey].(float64); ok && value == 0 {
			disabled5h = true
		}
		if value, ok := normalized[OpenAIAutoResetCredit7dThresholdExtraKey].(float64); ok && value == 0 {
			disabled7d = true
		}
		if disabled5h && disabled7d {
			return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_CONDITION_REQUIRED", "at least one automatic reset credit condition must be selected")
		}
	}
	// 临期驱动兑换小时数：0=关闭，上限一年，拒绝 NaN/Inf/负值。
	if hasExpire {
		value, ok := parseOpenAIAutoResetThreshold(normalized[OpenAIAutoResetCreditExpireHoursExtraKey])
		if !ok || !isValidOpenAIAutoResetExpireHours(value) {
			return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_AUTO_RESET_CREDIT_EXPIRE_HOURS_INVALID", "%s must be between 0 and 8760 hours (0 disables expiry-driven redemption)", OpenAIAutoResetCreditExpireHoursExtraKey)
		}
		normalized[OpenAIAutoResetCreditExpireHoursExtraKey] = value
	} else if enabled {
		normalized[OpenAIAutoResetCreditExpireHoursExtraKey] = openAIAutoResetCreditDefaultExpireHours
	}
	return normalized, nil
}

func stripOpenAIAutoResetCreditManagedExtra(extra map[string]any, stripConfig bool) map[string]any {
	if extra == nil {
		return nil
	}
	delete(extra, OpenAIAutoResetCreditStateExtraKey)
	if stripConfig {
		delete(extra, OpenAIAutoResetCreditEnabledExtraKey)
		delete(extra, OpenAIAutoResetCredit5hThresholdExtraKey)
		delete(extra, OpenAIAutoResetCredit7dThresholdExtraKey)
		delete(extra, OpenAIAutoResetCredit5hDisabledExtraKey)
		delete(extra, OpenAIAutoResetCredit7dDisabledExtraKey)
		delete(extra, OpenAIAutoResetCreditExpireHoursExtraKey)
	}
	return extra
}

func parseOpenAIAutoResetThreshold(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

// isValidOpenAIAutoResetThreshold 接受 0（该窗口禁用，RESET-01a）或
// [0.001, 1.0] 的启用阈值；历史账号未显式配置时仍由默认值 1.0 兜底。
func isValidOpenAIAutoResetThreshold(value float64) bool {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return false
	}
	return value == 0 || (value >= openAIAutoResetCreditMinimumThreshold && value <= 1)
}

func isValidOpenAIAutoResetExpireHours(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) &&
		value >= 0 && value <= openAIAutoResetCreditMaximumExpireHours
}

func cloneOpenAIAutoResetExtra(source map[string]any) map[string]any {
	if source == nil {
		return nil
	}
	cloned := make(map[string]any, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}
