package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestBuildChatPayloadReasoningEffort(t *testing.T) {
	msgs := []chatMessage{{Role: "user", Content: "x"}}
	cases := []struct {
		name   string
		target Target
		effort string
		want   string
	}{
		{"gemini hydrogen получает xhigh", Target{Provider: Gemini, Model: "gemini-4-hydrogen"}, "max", "xhigh"},
		{"gemini flash получает high", Target{Provider: Gemini, Model: "gemini-3.6-flash"}, "max", "high"},
		{"не-gemini получает high", Target{Provider: RouterHub, Model: "glm-5.3"}, "max", "high"},
		{"явный medium", Target{Provider: Gemini, Model: "gemini-3.6-flash"}, "medium", "medium"},
		{"xhigh у flash понижается", Target{Provider: Gemini, Model: "gemini-3.5-flash-lite"}, "xhigh", "high"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, extra := buildChatPayload(tc.target, msgs, GenOpts{ReasoningEffort: tc.effort})
			if !extra {
				t.Fatal("параметры не добавлены")
			}
			if got := p["reasoning_effort"]; got != tc.want {
				t.Fatalf("reasoning_effort=%v, ожидали %q", got, tc.want)
			}
			if p["model"] != tc.target.Model {
				t.Fatalf("model=%v", p["model"])
			}
			if _, ok := p["messages"]; !ok {
				t.Fatal("messages потерялись")
			}
		})
	}
}

func TestBuildChatPayloadOffAndExtras(t *testing.T) {
	msgs := []chatMessage{{Role: "user", Content: "x"}}
	p, extra := buildChatPayload(Target{Provider: Gemini, Model: "gemini-4-hydrogen"}, msgs, GenOpts{ReasoningEffort: "off"})
	if extra || p["reasoning_effort"] != nil {
		t.Fatalf("off не должен добавлять параметры: %+v", p)
	}

	temp := 0.0
	p, extra = buildChatPayload(Target{Provider: Gemini, Model: "m"}, msgs, GenOpts{Temperature: &temp, MaxTokens: 700, JSONMode: true})
	if !extra {
		t.Fatal("temperature/max_tokens/json не добавлены")
	}
	if p["temperature"] != 0.0 || p["max_tokens"] != 700 {
		t.Fatalf("temperature/max_tokens: %+v", p)
	}
	if _, ok := p["response_format"]; !ok {
		t.Fatal("response_format потерялся")
	}
}

func TestGenOptsFromContextMerge(t *testing.T) {
	t.Setenv("LLM_REASONING_EFFORT", "high")
	t.Setenv("LLM_TEMPERATURE", "0.3")
	t.Setenv("LLM_MAX_TOKENS", "1000")
	resetGenParamsCache()
	t.Cleanup(resetGenParamsCache)

	got := GenOptsFromContext(WithGenOpts(context.Background(), GenOpts{ReasoningEffort: "low"}))
	if got.ReasoningEffort != "low" {
		t.Fatalf("контекст должен переопределять effort, получили %q", got.ReasoningEffort)
	}
	if got.Temperature == nil || *got.Temperature != 0.3 || got.MaxTokens != 1000 {
		t.Fatalf("остальные поля должны прийти из env: %+v", got)
	}

	base := GenOptsFromContext(context.Background())
	if base.ReasoningEffort != "high" || base.MaxTokens != 1000 {
		t.Fatalf("без контекста берём env: %+v", base)
	}
}

// Провайдер, который не знает reasoning_effort: первый запрос с параметрами
// получает 400, повтор без них проходит, дальше параметры не шлются.
func TestGenParamsFallbackOnUnknownField(t *testing.T) {
	resetGenParamsCache()
	t.Cleanup(resetGenParamsCache)

	var calls, withParams atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["reasoning_effort"]; ok {
			withParams.Add(1)
			http.Error(w, `{"error":"unknown field reasoning_effort"}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	chain := []Target{{Provider: "gateway", Model: "m", url: srv.URL, key: "k"}}
	ctx := WithGenOpts(context.Background(), GenOpts{ReasoningEffort: "high"})
	res, err := Ask(ctx, chain, "sys", "user")
	if err != nil || res.Text != "ok" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if withParams.Load() != 1 || calls.Load() != 2 {
		t.Fatalf("ожидали 1 запрос с параметрами и 1 без, получили with=%d calls=%d", withParams.Load(), calls.Load())
	}
	if _, err := Ask(ctx, chain, "sys", "user"); err != nil {
		t.Fatal(err)
	}
	if withParams.Load() != 1 {
		t.Fatal("после отказа параметры снова ушли")
	}
}

func TestGenParamsRejected(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"незнакомое поле reasoning_effort", http.StatusBadRequest, `{"error":"unknown field reasoning_effort"}`, true},
		{"unsupported parameter", http.StatusBadRequest, `{"error":"unsupported parameter: max_tokens"}`, true},
		{"extra_forbidden", http.StatusUnprocessableEntity, `{"detail":[{"type":"extra_forbidden","loc":["body","response_format"]}]}`, true},
		{"additional properties", http.StatusBadRequest, `{"error":"additional properties are not allowed ('temperature' was unexpected)"}`, true},
		{"thinking не поддерживается", http.StatusBadRequest, `{"error":"thinking is not supported for this model"}`, true},
		{"неконкретный 400", http.StatusBadRequest, `{"error":"bad request"}`, false},
		{"превышение контекста", http.StatusBadRequest, `{"error":"context length exceeded: 9000 > 8192"}`, false},
		{"контекст + max_tokens", http.StatusBadRequest, `{"error":"This model's maximum context length is 8192 tokens. However, your request has 9000 tokens (max_tokens=700). Please reduce the length of the messages."}`, false},
		{"context_length_exceeded + temperature", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"too many tokens, temperature is ignored"}}`, false},
		{"битая картинка", http.StatusBadRequest, `{"error":"failed to decode image: invalid JPEG"}`, false},
		{"401 — проблема ключа", http.StatusUnauthorized, `unknown reasoning field`, false},
		{"500 — не повод откатывать параметры", http.StatusInternalServerError, `unknown field reasoning_effort`, false},
		{"неверный ключ", http.StatusBadRequest, `{"error":"API key not valid"}`, false},
		{"неизвестная модель", http.StatusBadRequest, `{"error":"model gemini-x not found"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := genParamsRejected(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("genParamsRejected(%d, %q) = %t, ожидали %t", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

// Отказ одной модели не должен отключать параметры генерации остальным
// моделям того же провайдера.
func TestGenParamsUnsupportedPerModel(t *testing.T) {
	resetGenParamsCache()
	t.Cleanup(resetGenParamsCache)

	msgs := []chatMessage{{Role: "user", Content: "x"}}
	bad := Target{Provider: "gateway", Model: "model-a", url: "https://api.example.com", key: "k"}
	good := Target{Provider: "gateway", Model: "model-b", url: "https://api.example.com", key: "k"}

	markGenParamsUnsupported(bad)
	if !genParamsUnsupported(bad) {
		t.Fatal("отказ модели model-a не запомнился")
	}
	if genParamsUnsupported(good) {
		t.Fatal("отказ model-a отключил параметры для model-b")
	}

	p, extra := buildChatPayload(good, msgs, GenOpts{ReasoningEffort: "high", MaxTokens: 100})
	if !extra || p["reasoning_effort"] != "high" || p["max_tokens"] != 100 {
		t.Fatalf("model-b должна получать параметры: %+v (extra=%t)", p, extra)
	}

	p, extra = buildChatPayload(bad, msgs, GenOpts{ReasoningEffort: "high", MaxTokens: 100})
	if extra || p["reasoning_effort"] != nil || p["max_tokens"] != nil {
		t.Fatalf("model-a должна получать только model+messages: %+v (extra=%t)", p, extra)
	}
}
