package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
)

const maxDirectToolRounds = 24

type httpAPISession struct {
	provider   string
	apiKey     string
	baseURL    string
	model      string
	client     *http.Client
	cfg        SessionConfig
	externalID string

	mu                sync.Mutex
	inTurn            bool
	activeCancel      context.CancelFunc
	interrupted       bool
	anthropicMessages []map[string]any
	openaiMessages    []map[string]any
	geminiContents    []map[string]any

	closing   atomic.Bool
	closeOnce sync.Once
	done      chan struct{}
}

func (r *Registry) startHTTPAPISession(ctx context.Context, provider string, cfg SessionConfig) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var (
		apiKey  string
		baseURL string
		model   = strings.TrimSpace(cfg.Model)
	)

	switch provider {
	case HarnessAnthropicAPI:
		apiKey = r.resolveSessionSecret(cfg, "ANTHROPIC_API_KEY")
		if apiKey == "" {
			return nil, fmt.Errorf("%w: ANTHROPIC_API_KEY", ErrMissingCredentials)
		}
		baseURL = strings.TrimRight(strings.TrimSpace(r.AnthropicBaseURL), "/")
		if baseURL == "" {
			baseURL = strings.TrimRight(r.resolveSessionSecret(cfg, "ANTHROPIC_BASE_URL"), "/")
		}
		if baseURL == "" {
			baseURL = DefaultAnthropicBaseURL
		}
		if model == "" {
			model = DefaultAnthropicModel
		}

	case HarnessOpenAIAPI:
		apiKey = r.resolveSessionSecret(cfg, "OPENAI_API_KEY")
		if apiKey == "" {
			return nil, fmt.Errorf("%w: OPENAI_API_KEY", ErrMissingCredentials)
		}
		baseURL = strings.TrimRight(strings.TrimSpace(r.OpenAIBaseURL), "/")
		if baseURL == "" {
			baseURL = strings.TrimRight(r.resolveSessionSecret(cfg, "OPENAI_BASE_URL"), "/")
		}
		if baseURL == "" {
			baseURL = DefaultOpenAIBaseURL
		}
		if model == "" {
			model = DefaultOpenAIModel
		}

	case HarnessGeminiAPI:
		apiKey = r.resolveSessionSecret(cfg, "GEMINI_API_KEY", "GOOGLE_API_KEY")
		if apiKey == "" {
			return nil, fmt.Errorf("%w: GEMINI_API_KEY", ErrMissingCredentials)
		}
		baseURL = strings.TrimRight(strings.TrimSpace(r.GeminiBaseURL), "/")
		if baseURL == "" {
			baseURL = strings.TrimRight(r.resolveSessionSecret(cfg, "GOOGLE_GEMINI_BASE_URL"), "/")
		}
		if baseURL == "" {
			baseURL = DefaultGeminiBaseURL
		}
		if model == "" {
			model = DefaultGeminiModel
		}
		model = strings.TrimPrefix(model, "models/")

	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedHarness, provider)
	}

	extID := strings.TrimSpace(cfg.ResumeRef)
	if extID == "" {
		extID = fmt.Sprintf("http-%s-%s", provider, uuid.NewString())
	}

	return &httpAPISession{
		provider:   provider,
		apiKey:     apiKey,
		baseURL:    baseURL,
		model:      model,
		client:     r.httpClient(),
		cfg:        cfg,
		externalID: extID,
		done:       make(chan struct{}),
	}, nil
}

func (s *httpAPISession) Harness() string {
	return s.provider
}

func (s *httpAPISession) ExternalID() string {
	return s.externalID
}

func (s *httpAPISession) Done() <-chan struct{} {
	return s.done
}

func (s *httpAPISession) Interrupt(_ context.Context) error {
	s.mu.Lock()
	s.interrupted = true
	cancel := s.activeCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *httpAPISession) Close(_ context.Context) error {
	s.closing.Store(true)
	s.closeOnce.Do(func() {
		s.mu.Lock()
		cancel := s.activeCancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		close(s.done)
	})
	return nil
}

func (s *httpAPISession) SendTurn(ctx context.Context, prompt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closing.Load() {
		return ErrSessionClosed
	}

	turnCtx, turnCancel := context.WithCancel(ctx)
	defer turnCancel()

	s.mu.Lock()
	if s.inTurn {
		s.mu.Unlock()
		return ErrTurnInProgress
	}
	s.inTurn = true
	s.interrupted = false
	s.activeCancel = turnCancel
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.inTurn = false
		s.activeCancel = nil
		s.mu.Unlock()
	}()

	var err error
	switch s.provider {
	case HarnessAnthropicAPI:
		err = s.runAnthropicTurn(turnCtx, prompt)
	case HarnessOpenAIAPI:
		err = s.runOpenAITurn(turnCtx, prompt)
	case HarnessGeminiAPI:
		err = s.runGeminiTurn(turnCtx, prompt)
	default:
		err = fmt.Errorf("%w: %s", ErrUnsupportedHarness, s.provider)
	}

	if err != nil {
		if s.closing.Load() {
			return ErrSessionClosed
		}
		s.mu.Lock()
		wasInterrupted := s.interrupted
		s.mu.Unlock()
		if wasInterrupted && ctx.Err() == nil {
			s.emit(Event{
				Kind:       EventTurnComplete,
				SessionRef: s.externalID,
				StopReason: "cancelled",
			})
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.emit(Event{
			Kind:         EventError,
			Text:         err.Error(),
			IsError:      true,
			AuthRequired: isAuthRequiredMessage(err.Error()),
			SessionRef:   s.externalID,
		})
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Anthropic Messages API (/v1/messages)
// ---------------------------------------------------------------------------

func (s *httpAPISession) runAnthropicTurn(ctx context.Context, prompt string) error {
	s.mu.Lock()
	working := append([]map[string]any(nil), s.anthropicMessages...)
	s.mu.Unlock()

	working = append(working, map[string]any{
		"role": "user",
		"content": []map[string]any{
			{"type": "text", "text": prompt},
		},
	})

	tools := buildAnthropicTools(s.cfg.DirectTools, s.cfg.DirectToolExec != nil)

	for round := 0; round < maxDirectToolRounds; round++ {
		payload := map[string]any{
			"model":      s.model,
			"max_tokens": 4096,
			"messages":   working,
		}
		if sys := strings.TrimSpace(s.cfg.SystemPrompt); sys != "" {
			payload["system"] = sys
		}
		if len(tools) > 0 {
			payload["tools"] = tools
		}

		reqBody, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/v1/messages", bytes.NewReader(reqBody))
		if err != nil {
			return err
		}
		req.Header.Set("x-api-key", s.apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("content-type", "application/json")

		respBytes, err := s.doHTTP(req)
		if err != nil {
			return err
		}

		var parsed struct {
			StopReason string           `json:"stop_reason"`
			Content    []map[string]any `json:"content"`
		}
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return fmt.Errorf("decode anthropic_api response: %w", err)
		}
		if len(parsed.Content) == 0 {
			return errors.New("anthropic_api returned empty content")
		}

		working = append(working, map[string]any{
			"role":    "assistant",
			"content": parsed.Content,
		})

		type anthropicToolUse struct {
			id    string
			name  string
			input map[string]any
		}
		var toolUses []anthropicToolUse

		for _, blk := range parsed.Content {
			switch stringField(blk, "type") {
			case "thinking":
				if th := stringField(blk, "thinking"); strings.TrimSpace(th) != "" {
					s.emit(Event{Kind: EventThought, Text: th})
				}
			case "", "text":
				if txt := stringField(blk, "text"); strings.TrimSpace(txt) != "" {
					s.emit(Event{Kind: EventAssistantMessage, Text: txt})
				}
			case "tool_use":
				inMap, _ := blk["input"].(map[string]any)
				if inMap == nil {
					inMap = map[string]any{}
				}
				toolUses = append(toolUses, anthropicToolUse{
					id:    firstNonEmpty(stringField(blk, "id"), fmt.Sprintf("toolu_%d_%d", round, len(toolUses))),
					name:  stringField(blk, "name"),
					input: inMap,
				})
			}
		}

		if len(toolUses) == 0 || s.cfg.DirectToolExec == nil {
			s.mu.Lock()
			s.anthropicMessages = working
			s.mu.Unlock()

			s.emit(Event{
				Kind:       EventTurnComplete,
				SessionRef: s.externalID,
				StopReason: firstNonEmpty(parsed.StopReason, "end_turn"),
			})
			return nil
		}

		toolResultBlocks := make([]map[string]any, 0, len(toolUses))
		for _, tu := range toolUses {
			s.emit(Event{
				Kind:     EventToolCall,
				CallID:   tu.id,
				ToolName: tu.name,
				Input:    tu.input,
			})

			res, isErr, execErr := s.cfg.DirectToolExec(ctx, tu.name, tu.input)
			if execErr != nil {
				isErr = true
				res = execErr.Error()
			}

			s.emit(Event{
				Kind:     EventToolResult,
				CallID:   tu.id,
				ToolName: tu.name,
				Content:  res,
				IsError:  isErr,
			})

			toolResultBlocks = append(toolResultBlocks, map[string]any{
				"type":        "tool_result",
				"tool_use_id": tu.id,
				"content":     formatToolResultString(res),
				"is_error":    isErr,
			})
		}

		working = append(working, map[string]any{
			"role":    "user",
			"content": toolResultBlocks,
		})
	}

	return errors.New("anthropic_api exceeded maximum tool-calling rounds")
}

func buildAnthropicTools(specs []ToolSpec, hasHandler bool) []map[string]any {
	if !hasHandler || len(specs) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(specs))
	for _, sp := range specs {
		name := strings.TrimSpace(sp.Name)
		if name == "" {
			continue
		}
		out = append(out, map[string]any{
			"name":         name,
			"description":  sp.Description,
			"input_schema": normalizeObjectJSONSchema(sp.InputSchema),
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// OpenAI Chat Completions API (/v1/chat/completions)
// ---------------------------------------------------------------------------

func (s *httpAPISession) runOpenAITurn(ctx context.Context, prompt string) error {
	s.mu.Lock()
	working := append([]map[string]any(nil), s.openaiMessages...)
	s.mu.Unlock()

	working = append(working, map[string]any{
		"role":    "user",
		"content": prompt,
	})

	tools := buildOpenAITools(s.cfg.DirectTools, s.cfg.DirectToolExec != nil)

	for round := 0; round < maxDirectToolRounds; round++ {
		reqMsgs := make([]map[string]any, 0, len(working)+1)
		if sys := strings.TrimSpace(s.cfg.SystemPrompt); sys != "" {
			reqMsgs = append(reqMsgs, map[string]any{
				"role":    "system",
				"content": sys,
			})
		}
		reqMsgs = append(reqMsgs, working...)

		payload := map[string]any{
			"model":    s.model,
			"messages": reqMsgs,
		}
		if len(tools) > 0 {
			payload["tools"] = tools
		}

		reqBody, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/v1/chat/completions", bytes.NewReader(reqBody))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+s.apiKey)
		req.Header.Set("Content-Type", "application/json")

		respBytes, err := s.doHTTP(req)
		if err != nil {
			return err
		}

		var parsed struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Message      struct {
					Role             string `json:"role"`
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return fmt.Errorf("decode openai_api response: %w", err)
		}
		if len(parsed.Choices) == 0 {
			return errors.New("openai_api returned zero choices")
		}

		choice := parsed.Choices[0]
		msg := choice.Message

		if strings.TrimSpace(msg.ReasoningContent) != "" {
			s.emit(Event{Kind: EventThought, Text: msg.ReasoningContent})
		}
		if strings.TrimSpace(msg.Content) != "" {
			s.emit(Event{Kind: EventAssistantMessage, Text: msg.Content})
		}

		assistantHist := map[string]any{
			"role":    "assistant",
			"content": msg.Content,
		}
		if len(msg.ToolCalls) > 0 {
			rawTCs := make([]map[string]any, 0, len(msg.ToolCalls))
			for idx, tc := range msg.ToolCalls {
				callID := firstNonEmpty(tc.ID, fmt.Sprintf("call_%d_%d", round, idx))
				rawTCs = append(rawTCs, map[string]any{
					"id":   callID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Function.Name,
						"arguments": tc.Function.Arguments,
					},
				})
			}
			assistantHist["tool_calls"] = rawTCs
		}
		working = append(working, assistantHist)

		if len(msg.ToolCalls) == 0 || s.cfg.DirectToolExec == nil {
			s.mu.Lock()
			s.openaiMessages = working
			s.mu.Unlock()

			s.emit(Event{
				Kind:       EventTurnComplete,
				SessionRef: s.externalID,
				StopReason: firstNonEmpty(choice.FinishReason, "stop"),
			})
			return nil
		}

		for idx, tc := range msg.ToolCalls {
			callID := firstNonEmpty(tc.ID, fmt.Sprintf("call_%d_%d", round, idx))
			argsMap := make(map[string]any)
			if rawArgs := strings.TrimSpace(tc.Function.Arguments); rawArgs != "" {
				_ = json.Unmarshal([]byte(rawArgs), &argsMap)
			}

			s.emit(Event{
				Kind:     EventToolCall,
				CallID:   callID,
				ToolName: tc.Function.Name,
				Input:    argsMap,
			})

			res, isErr, execErr := s.cfg.DirectToolExec(ctx, tc.Function.Name, argsMap)
			if execErr != nil {
				isErr = true
				res = execErr.Error()
			}

			s.emit(Event{
				Kind:     EventToolResult,
				CallID:   callID,
				ToolName: tc.Function.Name,
				Content:  res,
				IsError:  isErr,
			})

			contentStr := formatToolResultString(res)
			if isErr && !strings.Contains(strings.ToLower(contentStr), "error") {
				contentStr = "ERROR: " + contentStr
			}
			working = append(working, map[string]any{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      contentStr,
			})
		}
	}

	return errors.New("openai_api exceeded maximum tool-calling rounds")
}

func buildOpenAITools(specs []ToolSpec, hasHandler bool) []map[string]any {
	if !hasHandler || len(specs) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(specs))
	for _, sp := range specs {
		name := strings.TrimSpace(sp.Name)
		if name == "" {
			continue
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": sp.Description,
				"parameters":  normalizeObjectJSONSchema(sp.InputSchema),
			},
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Google Gemini GenerateContent API (/v1beta/models/<model>:generateContent)
// ---------------------------------------------------------------------------

func (s *httpAPISession) runGeminiTurn(ctx context.Context, prompt string) error {
	s.mu.Lock()
	working := append([]map[string]any(nil), s.geminiContents...)
	s.mu.Unlock()

	working = append(working, map[string]any{
		"role": "user",
		"parts": []map[string]any{
			{"text": prompt},
		},
	})

	tools := buildGeminiTools(s.cfg.DirectTools, s.cfg.DirectToolExec != nil)
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", s.baseURL, url.PathEscape(s.model))

	for round := 0; round < maxDirectToolRounds; round++ {
		payload := map[string]any{
			"contents": working,
		}
		if sys := strings.TrimSpace(s.cfg.SystemPrompt); sys != "" {
			payload["systemInstruction"] = map[string]any{
				"parts": []map[string]any{
					{"text": sys},
				},
			}
		}
		if len(tools) > 0 {
			payload["tools"] = tools
		}

		reqBody, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
		if err != nil {
			return err
		}
		req.Header.Set("x-goog-api-key", s.apiKey)
		req.Header.Set("Content-Type", "application/json")

		respBytes, err := s.doHTTP(req)
		if err != nil {
			return err
		}

		var parsed struct {
			Candidates []struct {
				FinishReason string `json:"finishReason"`
				Content      struct {
					Role  string           `json:"role"`
					Parts []map[string]any `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return fmt.Errorf("decode gemini_api response: %w", err)
		}
		if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
			return errors.New("gemini_api returned zero candidate parts")
		}

		cand := parsed.Candidates[0]
		working = append(working, map[string]any{
			"role":  "model",
			"parts": cand.Content.Parts,
		})

		type geminiFnCall struct {
			id   string
			name string
			args map[string]any
		}
		var fnCalls []geminiFnCall
		var textBuilder strings.Builder

		for _, part := range cand.Content.Parts {
			if boolField(part, "thought") {
				if th := stringField(part, "text"); strings.TrimSpace(th) != "" {
					s.emit(Event{Kind: EventThought, Text: th})
				}
				continue
			}
			if txt := stringField(part, "text"); txt != "" {
				textBuilder.WriteString(txt)
			}
			if fc, ok := part["functionCall"].(map[string]any); ok && fc != nil {
				argsMap, _ := fc["args"].(map[string]any)
				if argsMap == nil {
					argsMap = map[string]any{}
				}
				fnCalls = append(fnCalls, geminiFnCall{
					id:   firstNonEmpty(stringField(fc, "id"), fmt.Sprintf("gemini_call_%d_%d", round, len(fnCalls))),
					name: stringField(fc, "name"),
					args: argsMap,
				})
			}
		}

		if text := strings.TrimSpace(textBuilder.String()); text != "" {
			s.emit(Event{Kind: EventAssistantMessage, Text: text})
		}

		if len(fnCalls) == 0 || s.cfg.DirectToolExec == nil {
			s.mu.Lock()
			s.geminiContents = working
			s.mu.Unlock()

			s.emit(Event{
				Kind:       EventTurnComplete,
				SessionRef: s.externalID,
				StopReason: firstNonEmpty(cand.FinishReason, "STOP"),
			})
			return nil
		}

		fnResponseParts := make([]map[string]any, 0, len(fnCalls))
		for _, fc := range fnCalls {
			s.emit(Event{
				Kind:     EventToolCall,
				CallID:   fc.id,
				ToolName: fc.name,
				Input:    fc.args,
			})

			res, isErr, execErr := s.cfg.DirectToolExec(ctx, fc.name, fc.args)
			if execErr != nil {
				isErr = true
				res = execErr.Error()
			}

			s.emit(Event{
				Kind:     EventToolResult,
				CallID:   fc.id,
				ToolName: fc.name,
				Content:  res,
				IsError:  isErr,
			})

			var respObj map[string]any
			if m, ok := res.(map[string]any); ok && m != nil {
				respObj = make(map[string]any, len(m)+1)
				for k, v := range m {
					respObj[k] = v
				}
				if isErr {
					respObj["is_error"] = true
				}
			} else if isErr {
				respObj = map[string]any{
					"error":    formatToolResultString(res),
					"is_error": true,
				}
			} else {
				respObj = map[string]any{
					"result": res,
				}
			}

			fnResp := map[string]any{
				"name":     fc.name,
				"response": respObj,
			}
			fnResponseParts = append(fnResponseParts, map[string]any{
				"functionResponse": fnResp,
			})
		}

		working = append(working, map[string]any{
			"role":  "user",
			"parts": fnResponseParts,
		})
	}

	return errors.New("gemini_api exceeded maximum tool-calling rounds")
}

func buildGeminiTools(specs []ToolSpec, hasHandler bool) []map[string]any {
	if !hasHandler || len(specs) == 0 {
		return nil
	}
	decls := make([]map[string]any, 0, len(specs))
	for _, sp := range specs {
		name := strings.TrimSpace(sp.Name)
		if name == "" {
			continue
		}
		decl := map[string]any{
			"name":        name,
			"description": sp.Description,
		}
		if cleaned := cleanGeminiSchema(normalizeObjectJSONSchema(sp.InputSchema)); len(cleaned) > 0 {
			decl["parameters"] = cleaned
		}
		decls = append(decls, decl)
	}
	if len(decls) == 0 {
		return nil
	}
	return []map[string]any{
		{"functionDeclarations": decls},
	}
}

func normalizeObjectJSONSchema(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}
	out := make(map[string]any, len(in)+2)
	for k, v := range in {
		out[k] = v
	}
	if _, hasType := out["type"]; !hasType {
		out["type"] = "object"
	}
	if out["type"] == "object" {
		if _, hasProps := out["properties"]; !hasProps {
			out["properties"] = map[string]any{}
		}
	}
	return out
}

func cleanGeminiSchema(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		switch k {
		case "$schema", "additionalProperties", "$id", "default", "examples":
			continue
		}
		switch typed := v.(type) {
		case map[string]any:
			if k == "properties" {
				props := make(map[string]any, len(typed))
				for pk, pv := range typed {
					if pm, ok := pv.(map[string]any); ok {
						props[pk] = cleanGeminiSchema(pm)
					} else {
						props[pk] = pv
					}
				}
				out[k] = props
			} else {
				out[k] = cleanGeminiSchema(typed)
			}
		case []any:
			arr := make([]any, 0, len(typed))
			for _, elem := range typed {
				if em, ok := elem.(map[string]any); ok {
					arr = append(arr, cleanGeminiSchema(em))
				} else {
					arr = append(arr, elem)
				}
			}
			out[k] = arr
		default:
			out[k] = v
		}
	}
	return out
}

func formatToolResultString(res any) string {
	switch v := res.(type) {
	case nil:
		return "{}"
	case string:
		return v
	case []byte:
		return string(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(b)
	}
}

func (s *httpAPISession) doHTTP(req *http.Request) ([]byte, error) {
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s request failed: %w", s.provider, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", s.provider, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractHTTPAPIError(body)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("%s HTTP %d (authentication required): %s", s.provider, resp.StatusCode, msg)
		}
		return nil, fmt.Errorf("%s HTTP %d: %s", s.provider, resp.StatusCode, msg)
	}
	return body, nil
}

func extractHTTPAPIError(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "empty error response"
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) == nil {
		if msg := extractErrorMessage(obj); msg != "" && msg != "unknown error" {
			return truncateText(msg, 280)
		}
	}
	return truncateText(trimmed, 280)
}

func (s *httpAPISession) emit(ev Event) {
	emitEvent(s.cfg.OnEvent, ev, s.apiKey)
}
