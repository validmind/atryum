package invocation

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An LLM reply past the cap fails the judge call instead of being read whole.
func TestJudgeReplyIsCapped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"APPROVE"}}],"pad":"` + strings.Repeat("x", 11<<20) + `"}`))
	}))
	defer server.Close()
	e := NewLocalEvaluatorClient(nil)
	if _, _, err := e.callOpenAI(context.Background(), LocalLLMConfig{Provider: "openai_compatible", Model: "m", BaseURL: server.URL}, "s", "u"); err == nil {
		t.Fatal("callOpenAI accepted an 11 MiB reply")
	}
}
