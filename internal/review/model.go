package review

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type Scripted struct{}

// Scripted exercises the same message exchange as the live adapter.
func (s Scripted) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return s, nil
}

func (s Scripted) Stream(ctx context.Context, history []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	message, err := s.Generate(ctx, history, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{message}), nil
}

func (Scripted) Generate(_ context.Context, history []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	evidence := map[string]string{}
	turns := 0
	for _, message := range history {
		if message.Role == schema.Tool {
			turns++
			var found map[string]string
			if err := json.Unmarshal([]byte(message.Content), &found); err != nil {
				return nil, err
			}
			for id, body := range found {
				evidence[id] = body
			}
		}
	}
	if turns == 0 || (turns == 1 && strings.Contains(history[1].Content, "Independently")) {
		query := "budget"
		if turns == 1 {
			query = "confirmation"
		}
		return &schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{
			ID: query, Type: "function", Function: schema.FunctionCall{Name: "lookup", Arguments: fmt.Sprintf("{\"query\":%q}", query)},
		}}}, nil
	}
	finding := Finding{Status: "uncertain", Reason: "The budget signature could not be established.", Sources: []string{}}
	budget := evidence["budget"]
	if budget != "" {
		finding.Sources = append(finding.Sources, "budget")
		switch {
		case strings.Contains(budget, "Signature: present"):
			finding.Status, finding.Reason = "supported", "The budget records a signature."
		case strings.Contains(budget, "Signature: blank"):
			finding.Status, finding.Reason = "missing", "The budget signature line is blank."
		}
	}
	if strings.Contains(evidence["confirmation"], "Signature: disputed") && budget != "" {
		finding.Status, finding.Reason = "uncertain", "The budget and confirmation contain conflicting signature records."
		finding.Sources = append(finding.Sources, "confirmation")
	}
	data, err := json.Marshal(finding)
	return schema.AssistantMessage(string(data), nil), err
}

func NewOpenAI(ctx context.Context, client *http.Client, apiKey, modelID string) (model.ToolCallingChatModel, error) {
	maxTokens := 1200
	return openai.NewChatModel(ctx, &openai.ChatModelConfig{
		HTTPClient: client, APIKey: apiKey, Model: modelID, MaxCompletionTokens: &maxTokens,
	})
}
