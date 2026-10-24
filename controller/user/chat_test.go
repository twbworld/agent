package user

import (
	"reflect"
	"testing"

	"github.com/sashabaranov/go-openai"
	"github.com/twbworld/agent/model/common"
)

func TestChatApi_trimHistory(t *testing.T) {
	api := &ChatApi{}

	msgU1 := common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: "问题1"}
	msgA1 := common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: "回答1"}
	msgU2 := common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: "问题2"}
	msgA2 := common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: "工具调用", ToolCalls: []openai.ToolCall{{ID: "call_1"}}}
	msgT1 := common.LLMMessage{Role: openai.ChatMessageRoleTool, Content: "工具结果", ToolCallID: "call_1"}
	msgU3 := common.LLMMessage{Role: openai.ChatMessageRoleUser, Content: "问题3"}
	msgA3 := common.LLMMessage{Role: openai.ChatMessageRoleAssistant, Content: "回答3"}

	tests := []struct {
		name                 string
		history              []common.LLMMessage
		maxRounds            int
		maxAssistantPerRound int // 在最新逻辑中未使用，仅占位
		want                 []common.LLMMessage
	}{
		{
			name:      "空历史记录",
			history:   []common.LLMMessage{},
			maxRounds: 3,
			want:      []common.LLMMessage{},
		},
		{
			name:      "限制轮数为0",
			history:   []common.LLMMessage{msgU1, msgA1},
			maxRounds: 0,
			want:      []common.LLMMessage{},
		},
		{
			name:      "保留最后1轮(包含工具调用)",
			history:   []common.LLMMessage{msgU1, msgA1, msgU2, msgA2, msgT1},
			maxRounds: 1,
			want:      []common.LLMMessage{msgU2, msgA2, msgT1}, // 逆序查找，遇到第1个User就截止
		},
		{
			name:      "保留最后2轮",
			history:   []common.LLMMessage{msgU1, msgA1, msgU2, msgA2, msgT1, msgU3, msgA3},
			maxRounds: 2,
			want:      []common.LLMMessage{msgU2, msgA2, msgT1, msgU3, msgA3},
		},
		{
			name:      "最大轮数超过实际轮数",
			history:   []common.LLMMessage{msgU1, msgA1},
			maxRounds: 5,
			want:      []common.LLMMessage{msgU1, msgA1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := api.trimHistory(tt.history, tt.maxRounds, tt.maxAssistantPerRound)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("trimHistory() = %v, want %v", got, tt.want)
			}
		})
	}
}
