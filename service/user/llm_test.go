package user

import (
	"context"
	"testing"
	"time"

	"github.com/sashabaranov/go-openai"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/config"
)

type mockLLMClient struct {
	chatFunc     func(req *llm.ChatRequest) (*openai.ChatCompletionMessage, error)
	chatAutoFunc func(req *llm.ChatRequest, handler func(context.Context, string, string) (string, error)) ([]common.LLMMessage, error)
}

func (m *mockLLMClient) Chat(ctx context.Context, req *llm.ChatRequest) (*openai.ChatCompletionMessage, error) {
	return m.chatFunc(req)
}
func (m *mockLLMClient) ChatAuto(ctx context.Context, req *llm.ChatRequest, handler func(context.Context, string, string) (string, error)) ([]common.LLMMessage, error) {
	return m.chatAutoFunc(req, handler)
}

func initLLMMockConfig() {
	global.InitConfig(&config.Config{
		Ai: config.Ai{
			MaxPromptLength: new(int64(1000)),
			MaxReActRounds:  new(uint(3)),
		},
	})
	global.Tz = time.Local
	global.Log = logrus.New()
}

func TestLLMService_Triage(t *testing.T) {
	initLLMMockConfig()
	mockLLM := &mockLLMClient{
		chatFunc: func(req *llm.ChatRequest) (*openai.ChatCompletionMessage, error) {
			jsonStr := `{"intent":"业务咨询","emotion":"平稳中性","urgency":"正常","matched_question_index":1}`
			return &openai.ChatCompletionMessage{Content: jsonStr}, nil
		},
	}
	global.LLMService = mockLLM
	svc := NewLLMService(&mockAlert{})

	res, err := svc.Triage(context.Background(), "你好", nil, []string{"问题1"}, common.Sender{})
	if err != nil {
		t.Fatalf("Triage() error = %v", err)
	}
	if res.Intent != "业务咨询" || res.MatchedQuestionIndex != 1 {
		t.Errorf("Triage() parsed incorrectly: %+v", res)
	}
}

func TestLLMService_RunReActLoop(t *testing.T) {
	initLLMMockConfig()
	mockLLM := &mockLLMClient{
		chatAutoFunc: func(req *llm.ChatRequest, handler func(context.Context, string, string) (string, error)) ([]common.LLMMessage, error) {
			_, err := handler(context.Background(), "transfer_to_human", `{"reason":"智能客服无法处理[转人工]"}`)
			if err == llm.ErrStopAuto {
				return []common.LLMMessage{}, nil
			}
			return []common.LLMMessage{{Role: openai.ChatMessageRoleAssistant, Content: "Direct Reply"}}, nil
		},
	}
	global.LLMService = mockLLM
	svc := NewLLMService(&mockAlert{})

	chatReq := &common.ChatRequest{Content: "我要转人工"}
	resp, _, err := svc.RunReActLoop(context.Background(), chatReq, nil, nil, common.Sender{})

	if err != nil {
		t.Fatalf("RunReActLoop() error = %v", err)
	}
	if !resp.TransferToHuman {
		t.Errorf("Expected TransferToHuman to be true")
	}
}
