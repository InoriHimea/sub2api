package service

import "net/http"

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	original := request
	request, observation := beginOpenAIHTTPAttempt(request)
	if request != original {
		// The observation copy must not hide one-shot body consumption from the
		// caller: the connection-reset retry guard inspects the original request's
		// GetBody to decide whether the body can be recreated.
		defer func() {
			if request.GetBody == nil {
				original.GetBody = nil
			}
		}()
	}
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return completeOpenAIHTTPDispatch(observation, response, err)
		}
	}
	// Compress only what goes over the wire, after every step that reads or
	// rewrites the body (including plugins) has run (upstream v0.2.28
	// codex-request zstd). Compression runs on the dispatched request; the
	// original caller's GetBody visibility stays governed by the deferred
	// reset guard above (OBS-01).
	if err := applyCodexRequestCompression(request, account); err != nil {
		return completeOpenAIHTTPDispatch(observation, nil, err)
	}
	response, err := s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
	return completeOpenAIHTTPDispatch(observation, response, err)
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// API Key 和未命中插件的账号保持各自原有的 HTTPUpstream 行为。
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	if useTLSFallback {
		return s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			account.ID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(account),
		)
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}
