package user

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/channel"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
)

// 剥离协程并发环境，同步执行以便做精确的单元测试断言
type mockSyncAsync struct{}
type mockAlert struct{}

func (m *mockAlert) SendAlert(ctx context.Context, key, message string, cooldown time.Duration) {}
func (m *mockSyncAsync) GoSafe(fn func())                                                       { fn() }

type mockVector struct{}

func (m *mockVector) Search(ctx context.Context, query string) ([]dao.SearchResult, error) {
	if strings.Contains(query, "fast") {
		return []dao.SearchResult{{Answer: "Fast Answer", Similarity: 0.99}}, nil
	}
	return nil, nil
}

type mockHistory struct{}

func (m *mockHistory) GetOrFetch(ctx context.Context, sessionID string, currentMsg string, fetcher func(context.Context) ([]common.LLMMessage, error), force ...bool) ([]common.LLMMessage, error) {
	return []common.LLMMessage{}, nil
}
func (m *mockHistory) Append(ctx context.Context, sessionID string, msgs ...common.LLMMessage) error {
	return nil
}
func (m *mockHistory) Set(ctx context.Context, sessionID string, msgs []common.LLMMessage) error {
	return nil
}

type mockAdapter struct {
	sentTexts []string
	mu        sync.Mutex
}

func (m *mockAdapter) Name() string                                                 { return "mock" }
func (m *mockAdapter) ParseRequest(ctx *gin.Context) (*channel.InboundEvent, error) { return nil, nil }
func (m *mockAdapter) SendCard(ctx context.Context, sID string, attrs common.CustomAttributes) error {
	return nil
}
func (m *mockAdapter) SendTyping(ctx context.Context, sID string, typing bool) error { return nil }
func (m *mockAdapter) TransferToHuman(ctx context.Context, sID string, reason enum.TransferToHuman, msg ...string) error {
	return nil
}
func (m *mockAdapter) SetSessionPending(ctx context.Context, sID string) error { return nil }
func (m *mockAdapter) AssignSession(ctx context.Context, sID string, attrs common.CustomAttributes, team *int) error {
	return nil
}
func (m *mockAdapter) FetchRemoteHistory(ctx context.Context, sID, msg string) ([]common.LLMMessage, error) {
	return nil, nil
}
func (m *mockAdapter) EnsureActiveSession(ctx context.Context, cID, sID string) (string, error) {
	return "123", nil
}

func (m *mockAdapter) SendText(ctx context.Context, sID, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentTexts = append(m.sentTexts, text)
	return nil
}

func TestChatService_HandleMessage_VectorHit(t *testing.T) {
	global.InitConfig(&config.Config{
		Ai: config.Ai{
			MaxPromptLength:           new(int64(1000)),
			VectorSimilarityThreshold: 0.9,
			HumanModeGracePeriod:      new(int64(900)), // 补全：避免 nil 解引用
			TransferGracePeriod:       new(int64(5)),   // 补全：避免 nil 解引用
		},
	})
	global.Tz = time.Local
	global.Log = logrus.New()
	global.CannedResponses = &common.CannedResponsesMap{Data: make(map[string]string)}
	global.ActiveLLMTasks = &common.ActiveTasksMap{Data: make(map[uint]common.TaskInfo)}

	adapter := &mockAdapter{}
	alert := &mockAlert{}
	svc := NewChatService(
		&mockSyncAsync{},
		alert,
		&mockVector{},
		&mockHistory{},
		NewLLMService(alert),
	)

	msg := &channel.InboundMessage{
		SessionID:  "100",
		MessageID:  "1",
		Content:    "fast question",
		IsFromUser: true,
	}

	// 依赖于 mockSyncAsync ，任务会完全同步执行阻塞直至结束
	svc.(*chatService).handleMessage(adapter, msg)

	adapter.mu.Lock()
	defer adapter.mu.Unlock()

	if len(adapter.sentTexts) == 0 || adapter.sentTexts[0] != "Fast Answer" {
		t.Errorf("Expected vector hit answer 'Fast Answer', got: %v", adapter.sentTexts)
	}
}

func TestChatService_CannedResponseHit(t *testing.T) {
	global.InitConfig(&config.Config{
		Ai: config.Ai{
			MaxPromptLength:      new(int64(1000)),
			HumanModeGracePeriod: new(int64(900)),
			TransferGracePeriod:  new(int64(5)),
		},
	})
	global.Tz = time.Local
	global.Log = logrus.New()
	global.CannedResponses = &common.CannedResponsesMap{Data: map[string]string{"ping": "pong"}}
	global.ActiveLLMTasks = &common.ActiveTasksMap{Data: make(map[uint]common.TaskInfo)}

	adapter := &mockAdapter{}
	svc := NewChatService(&mockSyncAsync{}, &mockAlert{}, &mockVector{}, &mockHistory{}, nil)

	msg := &channel.InboundMessage{
		SessionID:  "101",
		Content:    " Ping ", // 验证修剪和大小写匹配逻辑
		IsFromUser: true,
	}

	svc.(*chatService).handleMessage(adapter, msg)

	if len(adapter.sentTexts) == 0 || adapter.sentTexts[0] != "pong" {
		t.Errorf("Expected canned response 'pong', got: %v", adapter.sentTexts)
	}
}
