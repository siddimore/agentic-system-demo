package review

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type ungroundedModel struct{ Scripted }

func (m ungroundedModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func (m ungroundedModel) Generate(ctx context.Context, history []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	if len(history) == 2 {
		return m.Scripted.Generate(ctx, history, opts...)
	}
	return schema.AssistantMessage(`{"status":"supported","reason":"A signature exists.","sources":["another-case"]}`, nil), nil
}

func TestRejectUngroundedCitation(t *testing.T) {
	_, err := Run(context.Background(), ungroundedModel{}, Packet{Documents: map[string]string{"budget": "Signature: present"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "another-case") {
		t.Fatalf("expected citation validation error, got %v", err)
	}
}
