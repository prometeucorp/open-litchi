package jev_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometeucorp/open-litchi/internal/brain/jev"
	"github.com/prometeucorp/open-litchi/internal/hub"
)

func sampleTriageQuestions() map[string]jev.QuestionInput {
	return map[string]jev.QuestionInput{
		"is_relevant": {
			Type:         jev.QuestionTypeNoul,
			Instructions: "Esta thread contém informação relevante aos OKRs/escopo ou exige atenção?",
			Criteria:     map[string]string{"ignored": "must be omitted for noul"},
		},
		"needs_action": {
			Type:         jev.QuestionTypeNoul,
			Instructions: "Exige trabalho ativo além de responder texto?",
		},
		"resolves_open_item": {
			Type:         jev.QuestionTypeNoul,
			Instructions: "As últimas mensagens resolvem uma pendência aberta?",
		},
		"needs_followup": {
			Type:         jev.QuestionTypeNoul,
			Instructions: "Outra pessoa assumiu o próximo passo que preciso cobrar depois?",
		},
		"engage_mode": {
			Type:         jev.QuestionTypeChoice,
			Instructions: "Forma mais natural de interagir",
			Criteria: map[string]any{
				"none":          "Não interagir",
				"reaction_only": "Apenas reagir com emoji",
				"direct_reply":  "Responder diretamente",
				"ack_and_work":  "Dar ack curto e investigar",
			},
		},
		"action_kind": {
			Type:         jev.QuestionTypeChoice,
			Instructions: "Categoria principal de trabalho externo",
			ChoiceCriteria: map[string]string{
				"none":        "Nenhuma execução externa",
				"engineering": "Debuggar, escrever código ou revisar PR",
				"investigate": "Levantar logs ou métricas",
				"outreach":    "Cobrar outra pessoa",
				"organize":    "Estruturar tarefa ou documento",
			},
		},
		"urgency": {
			Type:          jev.QuestionTypeScore,
			Instructions:  "Nível de urgência temporal",
			ScoreCriteria: []string{"Assíncrono", "Hoje", "Bloqueando alguém", "Incidente / imediato"},
		},
	}
}

func TestVaultSanitizesTypeSafeAPIKey(t *testing.T) {
	dirty := "  export TYPESAFE_API_KEY = \"ts_live_abc123\n  def456\"  \n"
	got := hub.SanitizeSecretValue("TYPESAFE_API_KEY", dirty)
	if got != "ts_live_abc123def456" {
		t.Fatalf("SanitizeSecretValue(TYPESAFE_API_KEY) = %q, want %q", got, "ts_live_abc123def456")
	}
}

type handlerTransport struct {
	handler http.HandlerFunc
}

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.handler(rec, req)
	return rec.Result(), nil
}

func newMockHTTPClient(h http.HandlerFunc) *http.Client {
	return &http.Client{Transport: handlerTransport{handler: h}}
}

func TestClientClassifyWireFormatAndResponseParsing(t *testing.T) {
	var capturedURL, capturedAuth string
	var capturedBody map[string]any

	httpClient := newMockHTTPClient(func(w http.ResponseWriter, r *http.Request) {
		capturedURL = r.URL.String()
		capturedAuth = r.Header.Get("Authorization")
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			t.Fatalf("unmarshal request body: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
  "model": "jev-latest",
  "answers": {
    "is_relevant": { "noul": 0.94 },
    "needs_action": { "noul": 0.88 },
    "resolves_open_item": { "noul": 0.04 },
    "needs_followup": { "noul": 0.10 },
    "engage_mode": {
      "choice": "ack_and_work",
      "confidence": 0.91,
      "probabilities": {
        "none": 0.01,
        "reaction_only": 0.03,
        "direct_reply": 0.05,
        "ack_and_work": 0.91
      }
    },
    "action_kind": {
      "choice": "engineering",
      "confidence": 0.93,
      "probabilities": {
        "none": 0.02,
        "engineering": 0.93,
        "investigate": 0.05
      }
    },
    "urgency": {
      "score": 2.65,
      "confidence": 0.86,
      "probabilities": [0.01, 0.04, 0.24, 0.71]
    }
  },
  "usage": {
    "input_tokens": 612,
    "output_tokens": 31
  }
}`))
	})

	client := jev.NewClient("https://jev.typesafe.test/", "ts_secret_key")
	client.HTTPClient = httpClient
	res, err := client.Classify(context.Background(), jev.ClassifyRequest{
		State:     "## Thread\n[10:02] @ana: O endpoint /api/checkout está retornando 500 em prod após o deploy!",
		Questions: sampleTriageQuestions(),
	})
	if err != nil {
		t.Fatalf("Classify failed: %v", err)
	}

	if capturedURL != "https://jev.typesafe.test/v1/systemone" {
		t.Fatalf("url = %q, want https://jev.typesafe.test/v1/systemone", capturedURL)
	}
	if capturedAuth != "Bearer ts_secret_key" {
		t.Fatalf("Authorization = %q, want Bearer ts_secret_key", capturedAuth)
	}
	if capturedBody["model"] != "jev-latest" {
		t.Fatalf("request model = %v, want jev-latest", capturedBody["model"])
	}

	wireQuestions, ok := capturedBody["questions"].(map[string]any)
	if !ok {
		t.Fatalf("expected questions map in request body, got %T", capturedBody["questions"])
	}
	// Verify noul omits criteria even if Criteria was populated on QuestionInput.
	relWire := wireQuestions["is_relevant"].(map[string]any)
	if _, hasCriteria := relWire["criteria"]; hasCriteria {
		t.Fatalf("expected noul question to omit criteria, got: %+v", relWire)
	}
	// Verify choice serializes criteria as map.
	choiceWire := wireQuestions["action_kind"].(map[string]any)
	if _, ok := choiceWire["criteria"].(map[string]any); !ok {
		t.Fatalf("expected choice criteria map, got: %T (%+v)", choiceWire["criteria"], choiceWire)
	}
	// Verify score serializes criteria as slice.
	scoreWire := wireQuestions["urgency"].(map[string]any)
	if arr, ok := scoreWire["criteria"].([]any); !ok || len(arr) != 4 {
		t.Fatalf("expected 4 score criteria items, got: %T (%+v)", scoreWire["criteria"], scoreWire)
	}

	if res.Provider != jev.ProviderJev || res.Model != "jev-latest" {
		t.Fatalf("unexpected provider/model: %+v", res)
	}
	if res.InputTokens != 612 || res.OutputTokens != 31 {
		t.Fatalf("unexpected usage tokens: in=%d out=%d", res.InputTokens, res.OutputTokens)
	}
	if got := res.Signals["is_relevant"]; got != 0.94 {
		t.Fatalf("Signals[is_relevant] = %v (%T), want 0.94", got, got)
	}
	if got := res.Signals["action_kind"]; got != "engineering" {
		t.Fatalf("Signals[action_kind] = %v, want engineering", got)
	}
	if got := res.Signals["engage_mode"]; got != "ack_and_work" {
		t.Fatalf("Signals[engage_mode] = %v, want ack_and_work", got)
	}
	if got := res.Signals["urgency"]; got != 2.65 {
		t.Fatalf("Signals[urgency] = %v, want 2.65", got)
	}
	sigConf, ok := res.Signals["confidence"].(float64)
	if !ok || sigConf < 0.88 || math.Abs(sigConf-res.Confidence) > 1e-6 {
		t.Fatalf("expected high calibrated confidence in Signals and ClassifyResult, got sig=%v res=%v", res.Signals["confidence"], res.Confidence)
	}
	if res.Probabilities["action_kind"]["engineering"] != 0.93 {
		t.Fatalf("unexpected action_kind probabilities: %+v", res.Probabilities["action_kind"])
	}
	if res.Probabilities["urgency"]["3"] != 0.71 {
		t.Fatalf("unexpected urgency array probabilities conversion: %+v", res.Probabilities["urgency"])
	}
}

func TestClientClassifyErrors(t *testing.T) {
	c := jev.NewClient("", "")
	if _, err := c.Classify(context.Background(), jev.ClassifyRequest{Questions: sampleTriageQuestions()}); !errors.Is(err, jev.ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey, got %v", err)
	}

	c2 := jev.NewClient("", "ts_key")
	if _, err := c2.Classify(context.Background(), jev.ClassifyRequest{}); !errors.Is(err, jev.ErrEmptyQuestions) {
		t.Fatalf("expected ErrEmptyQuestions, got %v", err)
	}

	c3 := jev.NewClient("", "ts_bad")
	c3.HTTPClient = newMockHTTPClient(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() != "https://api.typesafe.ai/v1/systemone" {
			t.Fatalf("default URL = %q, want https://api.typesafe.ai/v1/systemone", r.URL.String())
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
	})
	_, err := c3.Classify(context.Background(), jev.ClassifyRequest{
		State:     "hello",
		Questions: sampleTriageQuestions(),
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("expected HTTP 401 invalid api key error, got %v", err)
	}
}

func TestJSONPromptAndParseClassifyJSON(t *testing.T) {
	questions := sampleTriageQuestions()
	prompt := jev.JSONPromptForQuestions("Thread: build broken on main", questions)
	if !strings.Contains(prompt, `"is_relevant"`) || !strings.Contains(prompt, "engineering") || !strings.Contains(prompt, "build broken on main") {
		t.Fatalf("prompt missing expected question specs or state:\n%s", prompt)
	}

	fencedOutput := "Sure, here is the classification:\n```json\n" + `{
  "answers": {
    "is_relevant": { "noul": 0.91 },
    "needs_action": 0.84,
    "resolves_open_item": { "value": 0.05 },
    "needs_followup": 0.12,
    "engage_mode": { "choice": "ack_and_work", "confidence": 0.87 },
    "action_kind": "ENGINEERING",
    "urgency": { "score": 2.2, "confidence": 0.80 }
  }
}` + "\n```\n"

	res, err := jev.ParseClassifyJSON(fencedOutput, questions)
	if err != nil {
		t.Fatalf("ParseClassifyJSON failed: %v", err)
	}
	if res.Provider != jev.ProviderAgentFallback {
		t.Fatalf("Provider = %q, want %q", res.Provider, jev.ProviderAgentFallback)
	}
	if res.Signals["action_kind"] != "engineering" {
		t.Fatalf("expected case-normalized choice 'engineering', got %v", res.Signals["action_kind"])
	}
	if res.Signals["is_relevant"] != 0.91 || res.Signals["needs_action"] != 0.84 {
		t.Fatalf("unexpected noul signals: %+v", res.Signals)
	}
}

func TestHeuristicClassifyDistinguishesIncidentNoiseResolutionAndFollowup(t *testing.T) {
	questions := sampleTriageQuestions()
	contextHeader := "# Identity\nStaff Engineer owning checkout, deploys, incidents, and PR reviews.\n\n## Thread Transcript\n"

	// 1. Engineering incident mentioning operator -> relevant, engineering action, urgent.
	inc := jev.HeuristicClassify(
		contextHeader+"[11:00] @pedro: <@U_GUS> incidente P0 em prod! O checkout está dando panic 500 no repo redfish, consegue olhar o bug?",
		true,
		false,
		questions,
	)
	if inc.Provider != jev.ProviderHeuristic {
		t.Fatalf("Provider = %q, want heuristic", inc.Provider)
	}
	if inc.Signals["is_relevant"].(float64) < 0.70 {
		t.Fatalf("expected incident is_relevant >= 0.70, got %v", inc.Signals["is_relevant"])
	}
	if inc.Signals["needs_action"].(float64) < 0.60 {
		t.Fatalf("expected incident needs_action >= 0.60, got %v", inc.Signals["needs_action"])
	}
	if inc.Signals["action_kind"] != "engineering" {
		t.Fatalf("expected incident action_kind=engineering, got %v", inc.Signals["action_kind"])
	}
	if inc.Signals["urgency"].(float64) < 2.0 {
		t.Fatalf("expected incident urgency >= 2.0, got %v", inc.Signals["urgency"])
	}

	// 2. Casual #random message despite engineering words in contextHeader -> low relevance, no action!
	noise := jev.HeuristicClassify(
		contextHeader+"[09:00] @joao: Bom dia pessoal! Alguém anima almoço e cafezinho hoje?",
		false,
		false,
		questions,
	)
	if noise.Signals["is_relevant"].(float64) >= 0.35 {
		t.Fatalf("expected #random greeting is_relevant < 0.35 (ignoring context header keywords), got %v", noise.Signals["is_relevant"])
	}
	if noise.Signals["engage_mode"] != "none" {
		t.Fatalf("expected noise engage_mode=none, got %v", noise.Signals["engage_mode"])
	}

	// 3. Resolution message -> high resolves_open_item.
	resolved := jev.HeuristicClassify(
		contextHeader+"[14:20] @ana: PR merged e deployado, tudo resolvido e voltou ao normal!",
		false,
		false,
		questions,
	)
	if resolved.Signals["resolves_open_item"].(float64) < 0.65 {
		t.Fatalf("expected resolves_open_item >= 0.65, got %v", resolved.Signals["resolves_open_item"])
	}

	// 4. Follow-up promise -> high needs_followup.
	followup := jev.HeuristicClassify(
		contextHeader+"[16:10] @lucas: Deixa comigo, vou olhar amanhã cedo e te aviso até o fim do dia.",
		false,
		true,
		questions,
	)
	if followup.Signals["needs_followup"].(float64) < 0.60 {
		t.Fatalf("expected needs_followup >= 0.60, got %v", followup.Signals["needs_followup"])
	}
}
