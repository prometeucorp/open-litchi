package jev

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	DefaultBaseURL = "https://api.typesafe.ai"
	DefaultModel   = "jev-latest"

	QuestionTypeNoul   = "noul"
	QuestionTypeChoice = "choice"
	QuestionTypeScore  = "score"

	ProviderJev           = "jev"
	ProviderAgentFallback = "agent_fallback"
	ProviderHeuristic     = "heuristic"

	defaultHTTPTimeout = 15 * time.Second
	maxResponseBytes   = 4 * 1024 * 1024
)

var (
	ErrMissingAPIKey  = errors.New("typesafe api key is not configured")
	ErrEmptyQuestions = errors.New("jev classify requires at least one question")
)

// QuestionInput describes one System 1 evaluation question for TypeSafe Jev (/v1/systemone).
// For "noul", Criteria is omitted.
// For "choice", Criteria (or ChoiceCriteria) is a map[string]string of option key -> description.
// For "score", Criteria (or ScoreCriteria) is a []string of ordered rubric levels (0..N-1).
type QuestionInput struct {
	Type           string            `json:"type"`
	Instructions   string            `json:"instructions"`
	Criteria       any               `json:"criteria,omitempty"`
	ChoiceCriteria map[string]string `json:"-"`
	ScoreCriteria  []string          `json:"-"`
}

// NormalizedType returns "noul", "choice", or "score" (defaulting to "noul" when empty).
func (q QuestionInput) NormalizedType() string {
	switch strings.ToLower(strings.TrimSpace(q.Type)) {
	case QuestionTypeChoice:
		return QuestionTypeChoice
	case QuestionTypeScore:
		return QuestionTypeScore
	default:
		return QuestionTypeNoul
	}
}

// NormalizedChoiceCriteria extracts a map[string]string from ChoiceCriteria or Criteria.
func (q QuestionInput) NormalizedChoiceCriteria() map[string]string {
	if len(q.ChoiceCriteria) > 0 {
		out := make(map[string]string, len(q.ChoiceCriteria))
		for k, v := range q.ChoiceCriteria {
			k = strings.TrimSpace(k)
			if k != "" {
				out[k] = strings.TrimSpace(v)
			}
		}
		return out
	}
	out := make(map[string]string)
	switch raw := q.Criteria.(type) {
	case map[string]string:
		for k, v := range raw {
			k = strings.TrimSpace(k)
			if k != "" {
				out[k] = strings.TrimSpace(v)
			}
		}
	case map[string]any:
		for k, v := range raw {
			k = strings.TrimSpace(k)
			if k != "" {
				out[k] = strings.TrimSpace(fmt.Sprint(v))
			}
		}
	case map[any]any:
		for k, v := range raw {
			ks := strings.TrimSpace(fmt.Sprint(k))
			if ks != "" {
				out[ks] = strings.TrimSpace(fmt.Sprint(v))
			}
		}
	case []string:
		for _, item := range raw {
			k := strings.TrimSpace(item)
			if k != "" {
				out[k] = k
			}
		}
	case []any:
		for _, item := range raw {
			k := strings.TrimSpace(fmt.Sprint(item))
			if k != "" {
				out[k] = k
			}
		}
	}
	return out
}

// NormalizedScoreCriteria extracts an ordered []string rubric from ScoreCriteria or Criteria.
func (q QuestionInput) NormalizedScoreCriteria() []string {
	if len(q.ScoreCriteria) > 0 {
		out := make([]string, 0, len(q.ScoreCriteria))
		for _, s := range q.ScoreCriteria {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	switch raw := q.Criteria.(type) {
	case []string:
		out := make([]string, 0, len(raw))
		for _, s := range raw {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if t := strings.TrimSpace(fmt.Sprint(item)); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}

// MarshalJSON guarantees the exact TypeSafe /v1/systemone wire format:
// - "noul" omits "criteria"
// - "choice" serializes "criteria" as map[string]string
// - "score" serializes "criteria" as []string
func (q QuestionInput) MarshalJSON() ([]byte, error) {
	typ := q.NormalizedType()
	type wireQuestion struct {
		Type         string `json:"type"`
		Instructions string `json:"instructions"`
		Criteria     any    `json:"criteria,omitempty"`
	}
	w := wireQuestion{
		Type:         typ,
		Instructions: strings.TrimSpace(q.Instructions),
	}
	switch typ {
	case QuestionTypeChoice:
		choices := q.NormalizedChoiceCriteria()
		if len(choices) > 0 {
			w.Criteria = choices
		}
	case QuestionTypeScore:
		scores := q.NormalizedScoreCriteria()
		if len(scores) > 0 {
			w.Criteria = scores
		}
	case QuestionTypeNoul:
		// Always omit criteria for noul questions.
	}
	return json.Marshal(w)
}

// ClassifyRequest is the input to Client.Classify.
type ClassifyRequest struct {
	Model     string                   `json:"model"`
	State     string                   `json:"state"`
	Questions map[string]QuestionInput `json:"questions"`

	// Optional per-request overrides when sharing a single *Client instance.
	APIKey  string `json:"-"`
	BaseURL string `json:"-"`
}

// ClassifyResult holds the normalized System 1 classification output across TypeSafe Jev,
// CLI/API Agent fallback, and deterministic Heuristic fallback.
type ClassifyResult struct {
	Model         string                        `json:"model"`
	Signals       map[string]any                `json:"signals"`
	Probabilities map[string]map[string]float64 `json:"probabilities,omitempty"`
	Confidence    float64                       `json:"confidence"`
	InputTokens   int                           `json:"input_tokens"`
	OutputTokens  int                           `json:"output_tokens"`
	Provider      string                        `json:"provider"`
}

// Client talks to TypeSafe Jev's `POST <base_url>/v1/systemone` endpoint.
type Client struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

// NewClient constructs a TypeSafe Jev client with sensible defaults.
func NewClient(baseURL, apiKey string) *Client {
	return &Client{
		BaseURL: strings.TrimSpace(baseURL),
		APIKey:  strings.TrimSpace(apiKey),
		HTTPClient: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
	}
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: defaultHTTPTimeout}
}

func (c *Client) resolveBaseURL(override string) string {
	base := strings.TrimSpace(override)
	if base == "" && c != nil {
		base = strings.TrimSpace(c.BaseURL)
	}
	base = strings.TrimRight(base, "/")
	if base == "" {
		return DefaultBaseURL
	}
	return base
}

func (c *Client) resolveAPIKey(override string) string {
	key := strings.TrimSpace(override)
	if key == "" && c != nil {
		key = strings.TrimSpace(c.APIKey)
	}
	return key
}

// Classify evaluates req.Questions against req.State via `POST <base_url>/v1/systemone`.
func (c *Client) Classify(ctx context.Context, req ClassifyRequest) (ClassifyResult, error) {
	apiKey := c.resolveAPIKey(req.APIKey)
	if apiKey == "" {
		return ClassifyResult{}, ErrMissingAPIKey
	}
	if len(req.Questions) == 0 {
		return ClassifyResult{}, ErrEmptyQuestions
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = DefaultModel
	}

	wireReq := struct {
		Model     string                   `json:"model"`
		State     string                   `json:"state"`
		Questions map[string]QuestionInput `json:"questions"`
	}{
		Model:     model,
		State:     req.State,
		Questions: req.Questions,
	}

	bodyBytes, err := json.Marshal(wireReq)
	if err != nil {
		return ClassifyResult{}, fmt.Errorf("marshal jev request: %w", err)
	}

	endpoint := c.resolveBaseURL(req.BaseURL) + "/v1/systemone"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return ClassifyResult{}, fmt.Errorf("create jev request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return ClassifyResult{}, fmt.Errorf("jev /v1/systemone request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return ClassifyResult{}, fmt.Errorf("read jev /v1/systemone response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ClassifyResult{}, fmt.Errorf("jev /v1/systemone HTTP %d: %s", resp.StatusCode, extractHTTPErrorDetail(respBody))
	}

	res, err := parseSystemOnePayload(respBody, req.Questions, model, ProviderJev)
	if err != nil {
		return ClassifyResult{}, err
	}
	return res, nil
}

func extractHTTPErrorDetail(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "empty error response"
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) == nil {
		if errVal, ok := obj["error"]; ok {
			switch ev := errVal.(type) {
			case string:
				if strings.TrimSpace(ev) != "" {
					return truncate(strings.TrimSpace(ev), 240)
				}
			case map[string]any:
				if msg, ok := ev["message"].(string); ok && strings.TrimSpace(msg) != "" {
					return truncate(strings.TrimSpace(msg), 240)
				}
			}
		}
		if msg, ok := obj["message"].(string); ok && strings.TrimSpace(msg) != "" {
			return truncate(strings.TrimSpace(msg), 240)
		}
		if detail, ok := obj["detail"].(string); ok && strings.TrimSpace(detail) != "" {
			return truncate(strings.TrimSpace(detail), 240)
		}
	}
	return truncate(trimmed, 240)
}

type rawSystemOneResponse struct {
	Model   string                     `json:"model"`
	Answers map[string]json.RawMessage `json:"answers"`
	Usage   struct {
		InputTokens      int `json:"input_tokens"`
		OutputTokens     int `json:"output_tokens"`
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func parseSystemOnePayload(body []byte, questions map[string]QuestionInput, defaultModel, provider string) (ClassifyResult, error) {
	var raw rawSystemOneResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return ClassifyResult{}, fmt.Errorf("decode jev response: %w", err)
	}

	answersMap := raw.Answers
	if len(answersMap) == 0 {
		// Support flat JSON responses (e.g. from CLI/API fallback agents) where keys live at top-level.
		var top map[string]json.RawMessage
		if err := json.Unmarshal(body, &top); err == nil {
			answersMap = make(map[string]json.RawMessage, len(questions))
			for qKey := range questions {
				if val, ok := top[qKey]; ok {
					answersMap[qKey] = val
				}
			}
			if sigRaw, ok := top["signals"]; ok && len(answersMap) == 0 {
				var sigMap map[string]json.RawMessage
				if json.Unmarshal(sigRaw, &sigMap) == nil {
					answersMap = sigMap
				}
			}
		}
	}

	model := strings.TrimSpace(raw.Model)
	if model == "" {
		model = defaultModel
	}

	signals := make(map[string]any, len(questions)+1)
	probs := make(map[string]map[string]float64, len(questions))

	keys := sortedQuestionKeys(questions)
	var confSum float64
	var confCount int

	for _, key := range keys {
		q := questions[key]
		ansRaw, hasAns := answersMap[key]
		val, qProbs, qConf := parseQuestionAnswer(q, ansRaw, hasAns)
		signals[key] = val
		if len(qProbs) > 0 {
			probs[key] = qProbs
		}
		confSum += qConf
		confCount++
	}

	overallConf := 0.5
	if confCount > 0 {
		overallConf = round4(clamp01(confSum / float64(confCount)))
	}
	if _, exists := signals["confidence"]; !exists {
		signals["confidence"] = overallConf
	}

	inTok := raw.Usage.InputTokens
	if inTok == 0 {
		inTok = raw.Usage.PromptTokens
	}
	outTok := raw.Usage.OutputTokens
	if outTok == 0 {
		outTok = raw.Usage.CompletionTokens
	}

	return ClassifyResult{
		Model:         model,
		Signals:       signals,
		Probabilities: probs,
		Confidence:    overallConf,
		InputTokens:   inTok,
		OutputTokens:  outTok,
		Provider:      provider,
	}, nil
}

func parseQuestionAnswer(q QuestionInput, raw json.RawMessage, present bool) (value any, probs map[string]float64, confidence float64) {
	typ := q.NormalizedType()
	switch typ {
	case QuestionTypeChoice:
		choices := q.NormalizedChoiceCriteria()
		defaultChoice := defaultChoiceKey(choices)
		if !present || len(bytes.TrimSpace(raw)) == 0 {
			return defaultChoice, nil, 0.5
		}

		var bareStr string
		if json.Unmarshal(raw, &bareStr) == nil {
			chosen := normalizeChoiceAnswer(bareStr, choices, defaultChoice)
			return chosen, map[string]float64{chosen: 0.75}, 0.75
		}

		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			var cand string
			for _, field := range []string{"choice", "value", "answer", "winner", "label"} {
				if s, ok := obj[field].(string); ok && strings.TrimSpace(s) != "" {
					cand = strings.TrimSpace(s)
					break
				}
			}
			pMap := parseProbabilitiesMap(obj["probabilities"], nil)
			if cand == "" && len(pMap) > 0 {
				cand = argmaxProb(pMap)
			}
			chosen := normalizeChoiceAnswer(cand, choices, defaultChoice)

			conf, hasConf := floatFromAny(obj["confidence"])
			if !hasConf {
				if len(pMap) > 0 {
					if p, ok := pMap[chosen]; ok {
						conf = p
						hasConf = true
					}
				}
			}
			if !hasConf {
				conf = 0.75
			}
			conf = round4(clamp01(conf))
			if len(pMap) == 0 && chosen != "" {
				pMap = map[string]float64{chosen: conf}
			}
			return chosen, pMap, conf
		}
		return defaultChoice, nil, 0.5

	case QuestionTypeScore:
		rubric := q.NormalizedScoreCriteria()
		maxScore := 3.0
		if len(rubric) > 1 {
			maxScore = float64(len(rubric) - 1)
		}
		if !present || len(bytes.TrimSpace(raw)) == 0 {
			return 0.0, nil, 0.5
		}

		if bareNum, ok := unmarshalBareFloat(raw); ok {
			val := round4(clampRange(bareNum, 0, maxScore))
			return val, nil, 0.75
		}

		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			var scoreVal float64
			var hasScore bool
			for _, field := range []string{"score", "value", "answer"} {
				if f, ok := floatFromAny(obj[field]); ok {
					scoreVal = f
					hasScore = true
					break
				}
			}
			pMap := parseProbabilitiesMap(obj["probabilities"], rubric)
			if !hasScore && len(pMap) > 0 {
				scoreVal = expectedScoreFromProbs(pMap)
				hasScore = true
			}
			scoreVal = round4(clampRange(scoreVal, 0, maxScore))

			conf, hasConf := floatFromAny(obj["confidence"])
			if !hasConf {
				if len(pMap) > 0 {
					conf = maxProbValue(pMap)
				} else if hasScore {
					conf = 0.75
				} else {
					conf = 0.5
				}
			}
			conf = round4(clamp01(conf))
			return scoreVal, pMap, conf
		}
		return 0.0, nil, 0.5

	default: // QuestionTypeNoul
		if !present || len(bytes.TrimSpace(raw)) == 0 {
			return 0.0, map[string]float64{"true": 0.0, "false": 1.0}, 0.5
		}

		if bareNum, ok := unmarshalBareFloat(raw); ok {
			p := round4(clamp01(bareNum))
			conf := round4(noulCalibratedConfidence(p))
			return p, map[string]float64{"true": p, "false": round4(1 - p)}, conf
		}
		var bareBool bool
		if json.Unmarshal(raw, &bareBool) == nil {
			p := 0.0
			if bareBool {
				p = 1.0
			}
			return p, map[string]float64{"true": p, "false": round4(1 - p)}, 0.9
		}

		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			var p float64
			var hasP bool
			for _, field := range []string{"noul", "value", "probability", "prob", "score", "answer"} {
				if f, ok := floatFromAny(obj[field]); ok {
					p = f
					hasP = true
					break
				}
				if b, ok := obj[field].(bool); ok {
					if b {
						p = 0.9
					} else {
						p = 0.1
					}
					hasP = true
					break
				}
			}
			pMap := parseProbabilitiesMap(obj["probabilities"], nil)
			if !hasP && len(pMap) > 0 {
				if tp, ok := pMap["true"]; ok {
					p = tp
					hasP = true
				} else if yp, ok := pMap["yes"]; ok {
					p = yp
					hasP = true
				}
			}
			p = round4(clamp01(p))
			if len(pMap) == 0 {
				pMap = map[string]float64{"true": p, "false": round4(1 - p)}
			}

			conf, hasConf := floatFromAny(obj["confidence"])
			if !hasConf {
				if hasP {
					conf = noulCalibratedConfidence(p)
				} else {
					conf = 0.5
				}
			}
			conf = round4(clamp01(conf))
			return p, pMap, conf
		}
		return 0.0, map[string]float64{"true": 0.0, "false": 1.0}, 0.5
	}
}

// noulCalibratedConfidence maps a Bernoulli probability p in [0, 1] to decision confidence
// max(p, 1-p) in [0.5, 1.0] (matching binary choice winning-class probability).
func noulCalibratedConfidence(p float64) float64 {
	p = clamp01(p)
	return math.Max(p, 1.0-p)
}

// JSONPromptForQuestions builds a deterministic structured JSON classification prompt
// so a CLI/API Agent can evaluate the exact same QuestionInput map when TYPESAFE_API_KEY
// is absent or a classifier node selects `agent_fallback`.
// Pair with ParseClassifyJSON to turn the agent's raw output into a ClassifyResult.
func JSONPromptForQuestions(state string, questions map[string]QuestionInput) string {
	keys := sortedQuestionKeys(questions)
	var sb strings.Builder
	sb.WriteString("You are a fast, calibrated System 1 triage classifier.\n")
	sb.WriteString("Evaluate the state transcript below against every requested question and respond ONLY with a single valid JSON object (no markdown fences, no commentary).\n\n")
	sb.WriteString("### Required JSON Output Format\n")
	sb.WriteString("{\n  \"answers\": {\n")
	for i, k := range keys {
		q := questions[k]
		comma := ","
		if i == len(keys)-1 {
			comma = ""
		}
		switch q.NormalizedType() {
		case QuestionTypeChoice:
			choices := sortedMapKeys(q.NormalizedChoiceCriteria())
			sb.WriteString(fmt.Sprintf("    %q: { \"choice\": %q, \"confidence\": 0.85 }%s\n", k, strings.Join(choices, "|"), comma))
		case QuestionTypeScore:
			rubric := q.NormalizedScoreCriteria()
			maxIdx := 3
			if len(rubric) > 1 {
				maxIdx = len(rubric) - 1
			}
			sb.WriteString(fmt.Sprintf("    %q: { \"score\": 0..%d, \"confidence\": 0.85 }%s\n", k, maxIdx, comma))
		default:
			sb.WriteString(fmt.Sprintf("    %q: { \"noul\": 0.0..1.0 }%s\n", k, comma))
		}
	}
	sb.WriteString("  }\n}\n\n")

	sb.WriteString("### Questions Specification\n")
	for _, k := range keys {
		q := questions[k]
		typ := q.NormalizedType()
		sb.WriteString(fmt.Sprintf("- %s (type=%s): %s\n", k, typ, strings.TrimSpace(q.Instructions)))
		switch typ {
		case QuestionTypeChoice:
			criteria := q.NormalizedChoiceCriteria()
			for _, ck := range sortedMapKeys(criteria) {
				sb.WriteString(fmt.Sprintf("    * %s: %s\n", ck, criteria[ck]))
			}
		case QuestionTypeScore:
			for idx, desc := range q.NormalizedScoreCriteria() {
				sb.WriteString(fmt.Sprintf("    * %d: %s\n", idx, desc))
			}
		}
	}

	sb.WriteString("\n### State Transcript\n")
	sb.WriteString(strings.TrimSpace(state))
	sb.WriteString("\n")
	return sb.String()
}

// ParseClassifyJSON parses a CLI/API fallback agent's JSON response (unwrapping optional
// markdown code fences or surrounding prose) into a normalized ClassifyResult.
func ParseClassifyJSON(raw string, questions map[string]QuestionInput) (ClassifyResult, error) {
	extracted, err := extractJSONObject(raw)
	if err != nil {
		return ClassifyResult{}, err
	}
	return parseSystemOnePayload([]byte(extracted), questions, "agent-fallback", ProviderAgentFallback)
}

// HeuristicClassify deterministically evaluates questions against state using lexical,
// structural (DM, @mention, question marks, resolution cues, incident/code cues), and
// rubric-overlap signals so dry-run circuit simulation works out of the box with zero API keys.
func HeuristicClassify(state string, mentionsSelf bool, isDM bool, questions map[string]QuestionInput) ClassifyResult {
	transcript := extractTranscriptFocus(state)
	lower := strings.ToLower(transcript)
	fullLower := strings.ToLower(state)

	hasQuestion := strings.Contains(transcript, "?")
	noiseHits := countPhraseHits(lower,
		"bom dia", "boa tarde", "boa noite", "parabéns", "happy birthday",
		"almoço", "lunch", "coffee", "cafezinho", "unsubscribe", "cold pitch",
		"agendar uma demo", "book a demo", "partnership opportunity",
	)
	resolveHits := countPhraseHits(lower,
		"resolvido", "resolvemos", "resolved", "fixed", "já subiu", "ja subiu",
		"merged", "deployado", "deployed", "mitigated", "all green",
		"voltou ao normal", "fechado", "encerrado", "issue closed", "pr merged",
	)
	incidentHits := countPhraseHits(lower,
		"incidente", "incident", "sev1", "sev2", "sev-1", "sev-2", "p0", "p1",
		"outage", "fora do ar", "down", "500", "502", "503", "504", "panic",
		"rollback", "bloqueando", "blocking", "urgente", "urgent", "imediato", "asap",
	)
	engHits := countPhraseHits(lower,
		"bug", "erro", "error", "exception", "stacktrace", "timeout", "race",
		"deadlock", "leak", "failing", "quebrou", "broken", "fix", "patch",
		"pull request", " pr ", "pr #", "review", "repo", "branch", "commit",
		"migration", "query", "sql", "build", "test", "deploy", "código", "codigo",
	)
	investigateHits := countPhraseHits(lower,
		"investigar", "investigate", "logs", "metrics", "métricas", "grafana",
		"datadog", "sentry", "trace", "root cause", "por que", "porque", "why is",
		"checar", "verificar", "debug",
	)
	outreachHits := countPhraseHits(lower,
		"cobrar", "ping", "chamar", "delegar", "delegate", "alinha com",
		"alinhar com", "falar com", "check with", "sync with", "encaminhar",
	)
	organizeHits := countPhraseHits(lower,
		"organizar", "organize", "roadmap", "ticket", "linear", "jira",
		"documento", "rfc", "spec", "planejar", "ata", "action items", "backlog",
	)
	followupHits := countPhraseHits(lower,
		"vou ver", "vou olhar", "te aviso", "volto aqui", "amanhã", "amanha",
		"tomorrow", "by eod", "até o fim do dia", "ate o fim do dia", "i'll check",
		"i will check", "will follow up", "fico de", "deixa comigo", "prometo", "eta",
	)
	knowledgeHits := countPhraseHits(lower,
		"decidimos", "decisão", "decisao", "decision", "agreed", "ficou definido",
		"mudamos para", "novo padrão", "novo padrao", "arquitetura", "architecture",
		"postmortem", "aprendizado", "fyi", "tl;dr", "nota:", "importante:",
	)
	highBlastHits := countPhraseHits(lower,
		"prod", "production", "produção", "producao", "billing", "pagamento",
		"payment", "auth", "security", "segurança", "seguranca", "cliente",
		"customer", "delete", "drop", "migration", "contrato", "prazo", "deadline",
	)
	okrHits := countPhraseHits(lower,
		"okr", "kr", "meta", "objetivo", "q1", "q2", "q3", "q4", "sla", "slo",
	)

	workHits := incidentHits + engHits + investigateHits + outreachHits + organizeHits

	// Core calibrated probabilities in [0, 1].
	relevance := 0.28
	if isDM {
		relevance += 0.34
	}
	if mentionsSelf {
		relevance += 0.36
	}
	if incidentHits > 0 {
		relevance += 0.42
	}
	if engHits > 0 || investigateHits > 0 {
		relevance += math.Min(0.32, float64(engHits+investigateHits)*0.14)
	}
	if outreachHits > 0 || organizeHits > 0 || knowledgeHits > 0 || followupHits > 0 {
		relevance += 0.18
	}
	if resolveHits > 0 {
		relevance += 0.22
	}
	if okrHits > 0 {
		relevance += 0.16
	}
	if noiseHits > 0 && workHits == 0 && !mentionsSelf {
		relevance -= 0.28
	}
	relevance = clampRange(relevance, 0.05, 0.98)

	resolvesOpen := 0.08
	if resolveHits > 0 {
		resolvesOpen = clampRange(0.68+float64(resolveHits)*0.10, 0.68, 0.95)
	}

	needsAction := 0.12
	if engHits > 0 || incidentHits > 0 || investigateHits > 0 {
		needsAction += 0.44 + math.Min(0.32, float64(engHits+incidentHits+investigateHits)*0.11)
	} else if outreachHits > 0 || organizeHits > 0 {
		needsAction += 0.40 + math.Min(0.22, float64(outreachHits+organizeHits)*0.10)
	}
	if mentionsSelf && (hasQuestion || workHits > 0) {
		needsAction += 0.12
	}
	if resolveHits > 0 && incidentHits == 0 && !hasQuestion {
		needsAction *= 0.35
	}
	needsAction = clampRange(needsAction, 0.04, 0.96)

	needsEngage := 0.16
	if isDM {
		needsEngage += 0.44
	}
	if mentionsSelf {
		needsEngage += 0.42
	}
	if hasQuestion {
		needsEngage += 0.22
	}
	if incidentHits > 0 || needsAction >= 0.55 {
		needsEngage += 0.20
	}
	if noiseHits > 0 && workHits == 0 && !mentionsSelf && !isDM {
		needsEngage = 0.08
	}
	needsEngage = clampRange(needsEngage, 0.05, 0.97)

	extractKnowledge := 0.14
	if knowledgeHits > 0 {
		extractKnowledge = clampRange(0.60+float64(knowledgeHits)*0.12, 0.60, 0.94)
	} else if resolveHits > 0 && (incidentHits > 0 || engHits > 0) {
		extractKnowledge = 0.62
	}

	needsFollowup := 0.10
	if followupHits > 0 {
		needsFollowup = clampRange(0.64+float64(followupHits)*0.12, 0.64, 0.93)
	}

	signals := make(map[string]any, len(questions)+1)
	probs := make(map[string]map[string]float64, len(questions))

	keys := sortedQuestionKeys(questions)
	var confSum float64
	var confCount int

	for _, key := range keys {
		q := questions[key]
		keyLower := strings.ToLower(strings.TrimSpace(key))
		instLower := strings.ToLower(strings.TrimSpace(q.Instructions))

		switch q.NormalizedType() {
		case QuestionTypeChoice:
			choices := q.NormalizedChoiceCriteria()
			chosen, cProbs, cConf := heuristicChoice(
				keyLower, instLower, lower, choices,
				relevance, needsEngage, needsAction,
				engHits, incidentHits, investigateHits, outreachHits, organizeHits, hasQuestion, isDM, mentionsSelf,
			)
			signals[key] = chosen
			if len(cProbs) > 0 {
				probs[key] = cProbs
			}
			confSum += cConf
			confCount++

		case QuestionTypeScore:
			rubric := q.NormalizedScoreCriteria()
			maxScore := 3.0
			if len(rubric) > 1 {
				maxScore = float64(len(rubric) - 1)
			}
			scoreVal, sProbs, sConf := heuristicScore(
				keyLower, instLower, lower, rubric, maxScore,
				relevance, incidentHits, engHits, highBlastHits, okrHits, isDM, mentionsSelf,
			)
			signals[key] = scoreVal
			if len(sProbs) > 0 {
				probs[key] = sProbs
			}
			confSum += sConf
			confCount++

		default: // noul
			p := heuristicNoul(
				keyLower, instLower, lower, fullLower,
				relevance, extractKnowledge, needsEngage, needsAction, needsFollowup, resolvesOpen,
				isDM, mentionsSelf,
			)
			p = round4(clamp01(p))
			conf := round4(noulCalibratedConfidence(p))
			signals[key] = p
			probs[key] = map[string]float64{
				"true":  p,
				"false": round4(1 - p),
			}
			confSum += conf
			confCount++
		}
	}

	overallConf := 0.75
	if confCount > 0 {
		overallConf = round4(clamp01(confSum / float64(confCount)))
	}
	if _, exists := signals["confidence"]; !exists {
		signals["confidence"] = overallConf
	}

	return ClassifyResult{
		Model:         "heuristic-v1",
		Signals:       signals,
		Probabilities: probs,
		Confidence:    overallConf,
		InputTokens:   0,
		OutputTokens:  0,
		Provider:      ProviderHeuristic,
	}
}

func heuristicNoul(
	keyLower, instLower, transcriptLower, fullLower string,
	relevance, extractKnowledge, needsEngage, needsAction, needsFollowup, resolvesOpen float64,
	isDM, mentionsSelf bool,
) float64 {
	switch {
	case strings.Contains(keyLower, "resol") || strings.Contains(instLower, "resolv"):
		return resolvesOpen
	case strings.Contains(keyLower, "knowledge") || strings.Contains(keyLower, "memor") || strings.Contains(instLower, "memoriz"):
		return extractKnowledge
	case strings.Contains(keyLower, "followup") || strings.Contains(keyLower, "follow_up") || strings.Contains(instLower, "cobrar"):
		return needsFollowup
	case strings.Contains(keyLower, "action") || strings.Contains(keyLower, "work") || strings.Contains(instLower, "trabalho ativo"):
		return needsAction
	case strings.Contains(keyLower, "engage") || strings.Contains(keyLower, "reply") || strings.Contains(instLower, "responder"):
		return needsEngage
	case strings.Contains(keyLower, "relevan") || strings.Contains(instLower, "relevan"):
		return relevance
	default:
		overlap := tokenOverlapScore(instLower, transcriptLower)
		base := 0.22 + overlap*0.58
		if mentionsSelf || isDM {
			base += 0.12
		}
		if overlap == 0 && tokenOverlapScore(instLower, fullLower) > 0 {
			base += 0.05
		}
		return clampRange(base, 0.08, 0.94)
	}
}

func heuristicChoice(
	keyLower, instLower, transcriptLower string,
	choices map[string]string,
	relevance, needsEngage, needsAction float64,
	engHits, incidentHits, investigateHits, outreachHits, organizeHits int,
	hasQuestion, isDM, mentionsSelf bool,
) (string, map[string]float64, float64) {
	keys := sortedMapKeys(choices)
	if len(keys) == 0 {
		return "none", map[string]float64{"none": 0.8}, 0.8
	}

	weights := make(map[string]float64, len(keys))
	for _, k := range keys {
		weights[k] = 0.05 + tokenOverlapScore(strings.ToLower(k+" "+choices[k]), transcriptLower)*0.6
	}

	boostIfPresent := func(candidates []string, delta float64) bool {
		for _, cand := range candidates {
			for _, k := range keys {
				if strings.EqualFold(k, cand) || strings.Contains(strings.ToLower(k), cand) {
					weights[k] += delta
					return true
				}
			}
		}
		return false
	}

	switch {
	case strings.Contains(keyLower, "engage") || strings.Contains(instLower, "interagir"):
		if relevance < 0.35 || needsEngage < 0.40 {
			boostIfPresent([]string{"none"}, 0.85)
		} else if needsAction >= 0.58 {
			if !boostIfPresent([]string{"ack_and_work", "direct_reply"}, 0.80) {
				boostIfPresent([]string{"reply"}, 0.70)
			}
		} else if hasQuestion || isDM || mentionsSelf {
			boostIfPresent([]string{"direct_reply", "reply"}, 0.80)
		} else {
			boostIfPresent([]string{"reaction_only", "reaction"}, 0.75)
		}

	case strings.Contains(keyLower, "action") || strings.Contains(keyLower, "kind"):
		if needsAction < 0.42 {
			boostIfPresent([]string{"none"}, 0.85)
		} else if engHits > 0 || incidentHits > 0 {
			boostIfPresent([]string{"engineering", "code"}, 0.88)
		} else if investigateHits > 0 {
			boostIfPresent([]string{"investigate", "engineering"}, 0.82)
		} else if outreachHits > 0 {
			boostIfPresent([]string{"outreach", "delegate"}, 0.82)
		} else if organizeHits > 0 {
			boostIfPresent([]string{"organize", "decision"}, 0.80)
		} else if hasQuestion || isDM || mentionsSelf {
			boostIfPresent([]string{"decision", "investigate", "none"}, 0.65)
		} else {
			boostIfPresent([]string{"none"}, 0.70)
		}
	}

	pMap := normalizeDistribution(weights)
	winner := argmaxProb(pMap)
	if winner == "" {
		winner = defaultChoiceKey(choices)
	}
	conf := round4(clamp01(pMap[winner]))
	if conf < 0.5 {
		conf = 0.65
	}
	return winner, pMap, conf
}

func heuristicScore(
	keyLower, instLower, transcriptLower string,
	rubric []string,
	maxScore float64,
	relevance float64,
	incidentHits, engHits, highBlastHits, okrHits int,
	isDM, mentionsSelf bool,
) (float64, map[string]float64, float64) {
	ratio := 0.25 // normalized 0..1 before scaling to 0..maxScore
	switch {
	case strings.Contains(keyLower, "urgen") || strings.Contains(instLower, "urgên") || strings.Contains(instLower, "urgen"):
		ratio = 0.15
		if incidentHits > 0 {
			ratio = clampRange(0.75+float64(incidentHits)*0.10, 0.75, 0.98)
		} else if mentionsSelf || isDM {
			ratio = 0.52
			if engHits > 0 {
				ratio = 0.68
			}
		} else if engHits > 0 {
			ratio = 0.45
		}

	case strings.Contains(keyLower, "blast") || strings.Contains(keyLower, "risk") || strings.Contains(instLower, "risco"):
		ratio = 0.18
		if highBlastHits > 0 || incidentHits > 0 {
			ratio = clampRange(0.68+float64(highBlastHits+incidentHits)*0.10, 0.68, 0.96)
		} else if engHits > 0 {
			ratio = 0.42
		}

	case strings.Contains(keyLower, "okr") || strings.Contains(keyLower, "impact") || strings.Contains(instLower, "okr"):
		ratio = relevance * 0.65
		if okrHits > 0 || incidentHits > 0 {
			ratio = clampRange(ratio+0.28, 0.55, 0.95)
		}

	default:
		if len(rubric) > 1 {
			bestIdx := 0
			bestOverlap := 0.0
			for idx, desc := range rubric {
				ov := tokenOverlapScore(strings.ToLower(desc), transcriptLower)
				if ov > bestOverlap {
					bestOverlap = ov
					bestIdx = idx
				}
			}
			if bestOverlap > 0 {
				ratio = float64(bestIdx) / float64(len(rubric)-1)
			} else {
				ratio = relevance * 0.55
			}
		} else {
			ratio = relevance * 0.55
		}
	}

	score := round4(clampRange(ratio*maxScore, 0, maxScore))
	levels := int(math.Round(maxScore)) + 1
	if levels < 2 {
		levels = 4
	}
	weights := make(map[string]float64, levels)
	for i := 0; i < levels; i++ {
		dist := math.Abs(float64(i) - score)
		weights[strconv.Itoa(i)] = math.Exp(-1.6 * dist)
	}
	pMap := normalizeDistribution(weights)
	conf := round4(clampRange(maxProbValue(pMap), 0.55, 0.96))
	return score, pMap, conf
}

func extractTranscriptFocus(state string) string {
	trimmed := strings.TrimSpace(state)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	for _, marker := range []string{
		"## thread transcript",
		"## thread messages",
		"## transcript",
		"## messages",
		"## mensagens",
		"## thread",
		"### thread",
		"### messages",
		"--- thread",
		"=== thread",
	} {
		if idx := strings.LastIndex(lower, marker); idx >= 0 {
			tail := strings.TrimSpace(trimmed[idx+len(marker):])
			if tail != "" {
				return tail
			}
		}
	}
	return trimmed
}

func countPhraseHits(lowerText string, phrases ...string) int {
	hits := 0
	for _, p := range phrases {
		if p != "" && strings.Contains(lowerText, p) {
			hits++
		}
	}
	return hits
}

func tokenOverlapScore(queryLower, textLower string) float64 {
	tokens := significantTokens(queryLower)
	if len(tokens) == 0 {
		return 0
	}
	matched := 0
	for _, tok := range tokens {
		if strings.Contains(textLower, tok) {
			matched++
		}
	}
	return float64(matched) / float64(len(tokens))
}

func significantTokens(s string) []string {
	seen := make(map[string]struct{})
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		w := cur.String()
		cur.Reset()
		if len([]rune(w)) < 4 || isStopWord(w) {
			return
		}
		if _, dup := seen[w]; !dup {
			seen[w] = struct{}{}
			out = append(out, w)
		}
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return out
}

func isStopWord(w string) bool {
	switch w {
	case "esta", "este", "essa", "esse", "isso", "para", "como", "qual", "quais",
		"thread", "slack", "mensagem", "mensagens", "sobre", "algum", "alguma",
		"this", "that", "with", "from", "have", "does", "should", "what", "which",
		"when", "where", "there", "their", "about", "into", "only", "none":
		return true
	default:
		return false
	}
}

func normalizeDistribution(weights map[string]float64) map[string]float64 {
	sum := 0.0
	for _, v := range weights {
		if v > 0 {
			sum += v
		}
	}
	out := make(map[string]float64, len(weights))
	if sum <= 0 {
		n := float64(len(weights))
		if n == 0 {
			return out
		}
		for k := range weights {
			out[k] = round4(1.0 / n)
		}
		return out
	}
	for k, v := range weights {
		if v < 0 {
			v = 0
		}
		out[k] = round4(v / sum)
	}
	return out
}

func defaultChoiceKey(choices map[string]string) string {
	if len(choices) == 0 {
		return "none"
	}
	for _, preferred := range []string{"none", "ignore", "default"} {
		for k := range choices {
			if strings.EqualFold(k, preferred) {
				return k
			}
		}
	}
	keys := sortedMapKeys(choices)
	return keys[0]
}

func normalizeChoiceAnswer(cand string, choices map[string]string, fallback string) string {
	cand = strings.TrimSpace(cand)
	if cand == "" {
		return fallback
	}
	if len(choices) == 0 {
		return cand
	}
	if _, exact := choices[cand]; exact {
		return cand
	}
	for k := range choices {
		if strings.EqualFold(k, cand) {
			return k
		}
	}
	for k := range choices {
		if strings.Contains(strings.ToLower(cand), strings.ToLower(k)) {
			return k
		}
	}
	return fallback
}

func parseProbabilitiesMap(raw any, rubric []string) map[string]float64 {
	switch val := raw.(type) {
	case map[string]any:
		out := make(map[string]float64, len(val))
		for k, item := range val {
			if f, ok := floatFromAny(item); ok {
				out[strings.TrimSpace(k)] = round4(clamp01(f))
			}
		}
		if len(out) > 0 {
			return out
		}
	case []any:
		out := make(map[string]float64, len(val))
		for idx, item := range val {
			if f, ok := floatFromAny(item); ok {
				label := strconv.Itoa(idx)
				_ = rubric
				out[label] = round4(clamp01(f))
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func argmaxProb(probs map[string]float64) string {
	keys := make([]string, 0, len(probs))
	for k := range probs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	bestKey := ""
	bestVal := -1.0
	for _, k := range keys {
		if probs[k] > bestVal {
			bestVal = probs[k]
			bestKey = k
		}
	}
	return bestKey
}

func maxProbValue(probs map[string]float64) float64 {
	best := 0.0
	for _, v := range probs {
		if v > best {
			best = v
		}
	}
	return best
}

func expectedScoreFromProbs(probs map[string]float64) float64 {
	totalProb := 0.0
	weighted := 0.0
	for k, p := range probs {
		if idx, err := strconv.ParseFloat(strings.TrimSpace(k), 64); err == nil {
			weighted += idx * p
			totalProb += p
		}
	}
	if totalProb <= 0 {
		return 0
	}
	return weighted / totalProb
}

func unmarshalBareFloat(raw json.RawMessage) (float64, bool) {
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return f, true
	}
	return 0, false
}

func floatFromAny(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

func extractJSONObject(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty classification JSON output")
	}
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return trimmed, nil
	}

	// Scan for a balanced top-level JSON object `{ ... }`, handling string escapes and markdown fences.
	for start := 0; start < len(trimmed); start++ {
		if trimmed[start] != '{' {
			continue
		}
		depth := 0
		inStr := false
		escaped := false
		for i := start; i < len(trimmed); i++ {
			ch := trimmed[i]
			if inStr {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
				if ch == '"' {
					inStr = false
				}
				continue
			}
			switch ch {
			case '"':
				inStr = true
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					cand := trimmed[start : i+1]
					if json.Valid([]byte(cand)) {
						return cand, nil
					}
					break
				}
			}
		}
	}
	return "", fmt.Errorf("no valid JSON object found in classification response: %s", truncate(trimmed, 180))
}

func sortedQuestionKeys(m map[string]QuestionInput) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func clamp01(v float64) float64 {
	return clampRange(v, 0.0, 1.0)
}

func clampRange(v, lo, hi float64) float64 {
	if math.IsNaN(v) {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
