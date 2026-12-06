package review

import (
	"context"
	"encoding/json"
	"github.com/cloudwego/eino/schema"
	"io"
	"net/http"
	"strings"
	"testing"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestOpenAIToolExchange(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer test" {
			t.Fatal("incorrect model request")
		}
		var payload struct {
			Messages []schema.Message `json:"messages"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		body := `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call1","type":"function","function":{"name":"lookup","arguments":"{\"query\":\"budget\"}"}}]}}]}`
		if calls == 2 {
			history := payload.Messages
			if len(history) != 4 || len(history[2].ToolCalls) != 1 || history[2].ToolCalls[0].ID != "call1" || history[3].ToolCallID != "call1" ||
				!strings.Contains(history[3].Content, "Signature: present") {
				t.Fatalf("unexpected tool exchange: %+v", history)
			}
			body = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"status\":\"supported\",\"reason\":\"A signature is present.\",\"sources\":[\"budget\"]}"}}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	model, err := NewOpenAI(context.Background(), client, "test", "test-model")
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), model, Packet{Documents: map[string]string{"budget": "Signature: present"}}, nil)
	if err != nil || result.Finding.Status != "supported" || calls != 2 {
		t.Fatalf("unexpected run: %+v, %v, %d calls", result, err, calls)
	}
}
