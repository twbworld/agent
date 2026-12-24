package user

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	goredis "github.com/go-redis/redis/v8"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/channel"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/embedding"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"
)

// --- 测试替身 (Mocks) ---

type mockAsyncService struct {
	serviceCommon.AsyncService
	wg sync.WaitGroup
}

func (m *mockAsyncService) GoSafe(fn func()) {
	m.wg.Go(func() {
		fn()
	})
}

func (m *mockAsyncService) Wait() {
	m.wg.Wait()
}

type mockRedisService struct {
	redis.Service
	mu        sync.Mutex
	kv        map[string]string
	cooldowns map[string]bool
	setCalls  []string
	delCalls  []string
	expCalls  []string
	getErr    error
	setNXErr  error
}

func newMockRedisService() *mockRedisService {
	return &mockRedisService{
		kv:        make(map[string]string),
		cooldowns: make(map[string]bool),
	}
}

func (m *mockRedisService) Get(_ context.Context, key string) *goredis.StringCmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return goredis.NewStringResult("", m.getErr)
	}
	v, ok := m.kv[key]
	if !ok {
		return goredis.NewStringResult("", redis.ErrNil)
	}
	return goredis.NewStringResult(v, nil)
}

func (m *mockRedisService) Set(_ context.Context, key string, value any, _ time.Duration) *goredis.StatusCmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setCalls = append(m.setCalls, key)
	if s, ok := value.(string); ok {
		m.kv[key] = s
	} else {
		m.kv[key] = "1"
	}
	return goredis.NewStatusResult("OK", nil)
}

func (m *mockRedisService) Del(_ context.Context, keys ...string) *goredis.IntCmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, k := range keys {
		m.delCalls = append(m.delCalls, k)
		if _, ok := m.kv[k]; ok {
			delete(m.kv, k)
			n++
		}
	}
	return goredis.NewIntResult(n, nil)
}

func (m *mockRedisService) SetNX(_ context.Context, key string, value any, _ time.Duration) *goredis.BoolCmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setNXErr != nil {
		return goredis.NewBoolResult(false, m.setNXErr)
	}
	if _, exists := m.kv[key]; exists {
		return goredis.NewBoolResult(false, nil)
	}
	if s, ok := value.(string); ok {
		m.kv[key] = s
	} else {
		m.kv[key] = "1"
	}
	return goredis.NewBoolResult(true, nil)
}

func (m *mockRedisService) Expire(_ context.Context, key string, _ time.Duration) *goredis.BoolCmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expCalls = append(m.expCalls, key)
	_, ok := m.kv[key]
	return goredis.NewBoolResult(ok, nil)
}

func (m *mockRedisService) AcquireCooldown(_ context.Context, prefix, identifier string, _ time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := prefix + identifier
	if m.cooldowns[key] {
		return false
	}
	m.cooldowns[key] = true
	return true
}

type transferRecord struct {
	sessionID string
	reason    enum.TransferToHuman
	replyMsg  []string
}

type mockChannelAdapter struct {
	channel.Adapter
	mu sync.Mutex

	ensureSessionID string
	ensureErr       error
	sendTextErr     error
	setPendingErr   error
	remoteHistory   []*schema.Message
	remoteHistErr   error

	sentTexts      []string
	sentCards      []common.CustomAttributes
	typingCalls    []bool
	transfers      []transferRecord
	pendingCalls   []string
	assignedSessID []string
}

func (m *mockChannelAdapter) Name() string { return "mock" }

func (m *mockChannelAdapter) EnsureActiveSession(_ context.Context, _, _ string) (string, error) {
	if m.ensureErr != nil {
		return "", m.ensureErr
	}
	return m.ensureSessionID, nil
}

func (m *mockChannelAdapter) SendText(_ context.Context, _ string, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sendTextErr != nil {
		return m.sendTextErr
	}
	m.sentTexts = append(m.sentTexts, text)
	return nil
}

func (m *mockChannelAdapter) SendCard(_ context.Context, _ string, attrs common.CustomAttributes) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentCards = append(m.sentCards, attrs)
	return nil
}

func (m *mockChannelAdapter) SendTyping(_ context.Context, _ string, typing bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.typingCalls = append(m.typingCalls, typing)
	return nil
}

func (m *mockChannelAdapter) TransferToHuman(_ context.Context, sessionID string, reason enum.TransferToHuman, replyMsg ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.transfers = append(m.transfers, transferRecord{
		sessionID: sessionID,
		reason:    reason,
		replyMsg:  slices.Clone(replyMsg),
	})
	return nil
}

func (m *mockChannelAdapter) SetSessionPending(_ context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setPendingErr != nil {
		return m.setPendingErr
	}
	m.pendingCalls = append(m.pendingCalls, sessionID)
	return nil
}

func (m *mockChannelAdapter) AssignSession(_ context.Context, sessionID string, _ common.CustomAttributes, _ *int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.assignedSessID = append(m.assignedSessID, sessionID)
	return nil
}

func (m *mockChannelAdapter) FetchRemoteHistory(_ context.Context, _ string) ([]*schema.Message, error) {
	if m.remoteHistErr != nil {
		return nil, m.remoteHistErr
	}
	return m.remoteHistory, nil
}

type mockVectorService struct {
	fn func(ctx context.Context, query string) ([]dao.SearchResult, error)
}

func (m *mockVectorService) Search(ctx context.Context, query string) ([]dao.SearchResult, error) {
	if m.fn != nil {
		return m.fn(ctx, query)
	}
	return nil, nil
}

type mockHistoryService struct {
	mu       sync.Mutex
	history  []*schema.Message
	fetchErr error
	appended []*schema.Message
}

func (m *mockHistoryService) GetOrFetch(ctx context.Context, _ string, fetcher func(context.Context) ([]*schema.Message, error), _ ...bool) ([]*schema.Message, error) {
	m.mu.Lock()
	fetchErr := m.fetchErr
	hist := slices.Clone(m.history)
	m.mu.Unlock()

	if fetchErr != nil {
		return nil, fetchErr
	}
	if hist != nil {
		return hist, nil
	}
	if fetcher != nil {
		return fetcher(ctx)
	}
	return nil, nil
}

func (m *mockHistoryService) Append(_ context.Context, _ string, messages ...*schema.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appended = append(m.appended, messages...)
	return nil
}

func (m *mockHistoryService) AppendIfExists(_ context.Context, _ string, messages ...*schema.Message) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.history == nil {
		return false, nil
	}
	m.history = append(m.history, messages...)
	m.appended = append(m.appended, messages...)
	return true, nil
}

func (m *mockHistoryService) Set(_ context.Context, _ string, history []*schema.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.history = slices.Clone(history)
	return nil
}

type mockLLMService struct {
	triageFn func(ctx context.Context, content string, history []*schema.Message, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error)
	reactFn  func(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []*schema.Message, sender common.Sender) (*common.LLMComplexResponse, []*schema.Message, error)
}

func (m *mockLLMService) Triage(ctx context.Context, content string, history []*schema.Message, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error) {
	if m.triageFn != nil {
		return m.triageFn(ctx, content, history, retrievedQuestions, sender)
	}
	return &common.TriageResult{
		Intent:  string(enum.TriageIntentBusiness),
		Emotion: string(enum.TriageEmotionNeutral),
		Urgency: string(enum.TriageUrgencyNormal),
	}, nil
}

func (m *mockLLMService) RunReActLoop(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []*schema.Message, sender common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
	if m.reactFn != nil {
		return m.reactFn(ctx, req, referenceDocs, history, sender)
	}
	return &common.LLMComplexResponse{Reply: "默认AI回复"}, nil, nil
}

// --- 测试环境初始化与隔离 ---

func setupChatTestEnv(t *testing.T, rdb redis.Service) *config.Config {
	t.Helper()

	oldCfg := global.Config()
	oldLog := global.Log
	oldRedis := global.RedisClient

	global.CannedResponses.Lock()
	oldCanned := global.CannedResponses.Data
	global.CannedResponses.Data = make(map[string]string)
	global.CannedResponses.Unlock()

	global.ActiveLLMTasks.Lock()
	oldTasks := global.ActiveLLMTasks.Data
	global.ActiveLLMTasks.Data = make(map[uint]common.TaskInfo)
	global.ActiveLLMTasks.Unlock()

	logger := logrus.New()
	logger.SetOutput(io.Discard)
	global.Log = logger
	global.RedisClient = rdb

	cfg := &config.Config{
		Ai: config.Ai{
			MaxPromptLength:           new(int64(100)),
			VectorSimilarityThreshold: 0.85,
			VectorSearchMinSimilarity: 0.6,
			TriageContextQuestions:    new(uint(2)),
			TriageMaxHistoryRounds:    new(uint(2)),
			TransferGracePeriod:       new(int64(5)),
			HumanModeGracePeriod:      new(int64(900)),
			ItemCardTTL:               new(int64(3600)),
			AsyncJobTimeout:           5,
			ChatMaxHistoryRounds:      new(uint(5)),
			TransferMsgCooldown:       300,
			TransferKeywords:          []string{"人工", "转人工"},
		},
	}
	global.InitConfig(cfg)

	t.Cleanup(func() {
		global.InitConfig(oldCfg)
		global.Log = oldLog
		global.RedisClient = oldRedis

		global.CannedResponses.Lock()
		global.CannedResponses.Data = oldCanned
		global.CannedResponses.Unlock()

		global.ActiveLLMTasks.Lock()
		for _, task := range global.ActiveLLMTasks.Data {
			task.Cancel()
		}
		global.ActiveLLMTasks.Data = oldTasks
		global.ActiveLLMTasks.Unlock()
	})

	return cfg
}

func newTestChatService(async *mockAsyncService, vec VectorService, hist HistoryService, llmSvc LLMService, llmEnabled bool) *chatService {
	svc := NewChatService(async, nil, vec, hist, llmSvc).(*chatService)
	svc.llmAvailable = func() bool { return llmEnabled }
	return svc
}

// --- 单元测试用例 ---

func TestChatService_MatchCannedResponseAndUpdateTransferKeywords(t *testing.T) {
	setupChatTestEnv(t, nil)

	global.CannedResponses.Lock()
	global.CannedResponses.Data["运费"] = "满99元包邮"
	global.CannedResponses.Unlock()

	svc := newTestChatService(&mockAsyncService{}, nil, nil, nil, false)

	// 验证预设回复与大小写/空白归一化
	ans, isTransfer := svc.matchCannedResponse("  运费 ")
	if isTransfer || ans != "满99元包邮" {
		t.Fatalf("期望命中预设回复，实际: ans=%q, isTransfer=%v", ans, isTransfer)
	}

	// 验证初始转人工关键词
	_, isTransfer = svc.matchCannedResponse(" 人工 ")
	if !isTransfer {
		t.Fatal("期望命中转人工关键词 '人工'")
	}

	// 验证空文本不命中
	if ans, isTransfer = svc.matchCannedResponse("   "); ans != "" || isTransfer {
		t.Fatalf("空白文本不应命中任何规则: ans=%q, isTransfer=%v", ans, isTransfer)
	}

	// 验证热更新转人工关键词后旧词失效、新词生效
	svc.UpdateTransferKeywords([]string{"AgentPlease"})
	if _, isTransfer = svc.matchCannedResponse("人工"); isTransfer {
		t.Fatal("热更新后旧关键词不应继续触发转人工")
	}
	if _, isTransfer = svc.matchCannedResponse("agentplease"); !isTransfer {
		t.Fatal("热更新后新关键词(忽略大小写)应触发转人工")
	}
}

func TestChatService_TrimHistory(t *testing.T) {
	setupChatTestEnv(t, nil)
	svc := newTestChatService(&mockAsyncService{}, nil, nil, nil, false)

	if got := svc.trimHistory(nil, 2); len(got) != 0 {
		t.Fatalf("空历史应返回空切片，实际长度: %d", len(got))
	}
	if got := svc.trimHistory([]*schema.Message{schema.UserMessage("hi")}, 0); len(got) != 0 {
		t.Fatalf("maxRounds<=0 应返回空切片，实际长度: %d", len(got))
	}

	history := []*schema.Message{
		schema.UserMessage("u1"),
		schema.AssistantMessage("a1", nil),
		nil,
		schema.UserMessage("u2"),
		schema.AssistantMessage("a2", nil),
		schema.UserMessage("u3"),
		schema.AssistantMessage("a3", nil),
	}
	trimmed := svc.trimHistory(history, 2)
	if len(trimmed) != 4 {
		t.Fatalf("期望保留最近2轮共4条消息，实际: %d", len(trimmed))
	}
	want := []string{"u2", "a2", "u3", "a3"}
	for i, msg := range trimmed {
		if msg.Content != want[i] {
			t.Fatalf("第 %d 条消息期望 %q，实际 %q", i, want[i], msg.Content)
		}
	}
}

func TestChatService_Dispatch_WebwidgetTriggered(t *testing.T) {
	rdb := newMockRedisService()
	setupChatTestEnv(t, rdb)

	async := &mockAsyncService{}
	adapter := &mockChannelAdapter{ensureSessionID: "1001"}
	svc := newTestChatService(async, nil, nil, nil, false)

	svc.Dispatch(context.Background(), adapter, &channel.InboundEvent{
		Type:      channel.EventWebwidgetTriggered,
		ContactID: "10",
		SourceID:  "src_10",
		CustomAttrs: common.CustomAttributes{
			GoodsID:    "g_88",
			GoodsTitle: "测试商品",
		},
	})
	async.Wait()

	if len(adapter.sentCards) != 1 || adapter.sentCards[0].GoodsID != "g_88" {
		t.Fatalf("期望发送商品卡片 g_88，实际: %+v", adapter.sentCards)
	}
	if !slices.Equal(adapter.assignedSessID, []string{"1001"}) {
		t.Fatalf("期望分配会话 1001，实际: %v", adapter.assignedSessID)
	}

	// EnsureActiveSession 失败时应安静退出，不发送卡片
	adapterErr := &mockChannelAdapter{ensureErr: errors.New("chatwoot down")}
	svc.Dispatch(context.Background(), adapterErr, &channel.InboundEvent{
		Type:      channel.EventWebwidgetTriggered,
		ContactID: "10",
	})
	async.Wait()
	if len(adapterErr.sentCards) != 0 {
		t.Fatal("会话激活失败时不应发送卡片")
	}
}

func TestChatService_HandleMessage_GuardsAndPreemption(t *testing.T) {
	t.Run("丢弃过期消息与幂等重复消息", func(t *testing.T) {
		rdb := newMockRedisService()
		setupChatTestEnv(t, rdb)
		async := &mockAsyncService{}
		adapter := &mockChannelAdapter{}
		svc := newTestChatService(async, nil, nil, nil, false)

		// 1. 超过 300s 的过期消息丢弃
		svc.handleMessage(adapter, &channel.InboundMessage{
			SessionID:  "101",
			MessageID:  "m1",
			Content:    "你好",
			IsFromUser: true,
			CreatedAt:  time.Now().Add(-301 * time.Second),
		})
		async.Wait()
		if len(adapter.transfers) != 0 || len(adapter.sentTexts) != 0 {
			t.Fatal("过期消息不应被处理")
		}

		// 2. 幂等拦截：首次放行，重复 m2 拦截
		rdb.cooldowns[redis.KeyPrefixMessageHandled+"m2"] = true
		svc.handleMessage(adapter, &channel.InboundMessage{
			SessionID:  "101",
			MessageID:  "m2",
			Content:    "人工",
			IsFromUser: true,
			CreatedAt:  time.Now(),
		})
		async.Wait()
		if len(adapter.transfers) != 0 {
			t.Fatal("重复消息应被幂等拦截")
		}
	})

	t.Run("人工客服消息激活宽限期并清理转人工标志", func(t *testing.T) {
		rdb := newMockRedisService()
		rdb.kv[redis.KeyPrefixTransferGracePeriod+"202"] = "1"
		setupChatTestEnv(t, rdb)

		async := &mockAsyncService{}
		hist := &mockHistoryService{history: []*schema.Message{}}
		adapter := &mockChannelAdapter{}
		svc := newTestChatService(async, nil, hist, nil, false)

		svc.handleMessage(adapter, &channel.InboundMessage{
			SessionID:  "202",
			MessageID:  "m_agent",
			Content:    "您好，人工客服为您服务",
			IsFromUser: false,
			IsFromBot:  false,
			IsPrivate:  false,
			CreatedAt:  time.Now(),
		})
		async.Wait()

		if _, exists := rdb.kv[redis.KeyPrefixHumanModeActive+"202"]; !exists {
			t.Fatal("人工客服回复后应设置人工模式宽限期")
		}
		if _, exists := rdb.kv[redis.KeyPrefixTransferGracePeriod+"202"]; exists {
			t.Fatal("人工客服回复后应清除转人工宽限期标志")
		}
		if len(hist.appended) != 1 || hist.appended[0].Role != schema.Assistant {
			t.Fatalf("人工客服回复应计入会话历史，实际: %+v", hist.appended)
		}
	})

	t.Run("附件与超长消息取消在途任务并异步转人工", func(t *testing.T) {
		rdb := newMockRedisService()
		setupChatTestEnv(t, rdb)

		async := &mockAsyncService{}
		adapter := &mockChannelAdapter{}
		svc := newTestChatService(async, nil, nil, nil, false)

		taskCtx, taskCancel := context.WithCancel(context.Background())
		svc.storeTask("303", "old_msg", taskCancel)

		svc.handleMessage(adapter, &channel.InboundMessage{
			SessionID:      "303",
			MessageID:      "img_msg",
			IsFromUser:     true,
			HasAttachments: true,
			CreatedAt:      time.Now(),
		})
		async.Wait()

		if !errors.Is(taskCtx.Err(), context.Canceled) {
			t.Fatal("收到附件转人工时应取消同会话旧任务")
		}
		if len(adapter.transfers) != 1 || adapter.transfers[0].replyMsg[0] != string(enum.ReplyMsgUnsupportedAttachment) {
			t.Fatalf("期望异步发送不支持附件提示并转人工，实际: %+v", adapter.transfers)
		}

		// 超长消息拦截
		longContent := string(make([]rune, 101))
		svc.handleMessage(adapter, &channel.InboundMessage{
			SessionID:  "304",
			MessageID:  "long_msg",
			Content:    longContent,
			IsFromUser: true,
			CreatedAt:  time.Now(),
		})
		async.Wait()
		if len(adapter.transfers) != 2 || adapter.transfers[1].replyMsg[0] != string(enum.ReplyMsgPromptTooLong) {
			t.Fatalf("期望超长消息触发异步转人工，实际: %+v", adapter.transfers)
		}
	})

	t.Run("新消息抢占取消旧AI任务且不误转人工", func(t *testing.T) {
		rdb := newMockRedisService()
		setupChatTestEnv(t, rdb)

		async := &mockAsyncService{}
		adapter := &mockChannelAdapter{}
		started := make(chan struct{})
		release := make(chan struct{})

		vecSvc := &mockVectorService{
			fn: func(ctx context.Context, query string) ([]dao.SearchResult, error) {
				if query == "问题1" {
					close(started)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-release:
					}
				}
				return []dao.SearchResult{{Question: "问题2", Answer: "这是问题2的答案", Similarity: 0.95}}, nil
			},
		}
		hist := &mockHistoryService{history: []*schema.Message{}}
		svc := newTestChatService(async, vecSvc, hist, &mockLLMService{}, true)

		// 发送第一条消息，阻塞在向量检索阶段
		svc.Dispatch(context.Background(), adapter, &channel.InboundEvent{
			Type: channel.EventMessageCreated,
			Message: &channel.InboundMessage{
				SessionID:  "404",
				MessageID:  "m1",
				Content:    "问题1",
				IsFromUser: true,
				CreatedAt:  time.Now(),
			},
		})
		<-started

		// 发送第二条消息抢占第一条
		svc.Dispatch(context.Background(), adapter, &channel.InboundEvent{
			Type: channel.EventMessageCreated,
			Message: &channel.InboundMessage{
				SessionID:  "404",
				MessageID:  "m2",
				Content:    "问题2",
				IsFromUser: true,
				CreatedAt:  time.Now(),
			},
		})
		async.Wait()

		if len(adapter.transfers) != 0 {
			t.Fatalf("被抢占取消的任务不应误触发转人工，实际: %+v", adapter.transfers)
		}
		if !slices.Equal(adapter.sentTexts, []string{"这是问题2的答案"}) {
			t.Fatalf("期望仅发送问题2回复，实际: %v", adapter.sentTexts)
		}
		if len(hist.appended) != 3 ||
			hist.appended[0].Content != "问题1" ||
			hist.appended[1].Content != "问题2" ||
			hist.appended[2].Content != "这是问题2的答案" {
			t.Fatalf("期望连续消息完整保留 [问题1, 问题2, 这是问题2的答案]，实际: %+v", hist.appended)
		}
	})

	t.Run("ConversationResolved取消活跃任务", func(t *testing.T) {
		setupChatTestEnv(t, nil)
		svc := newTestChatService(&mockAsyncService{}, nil, nil, nil, false)
		ctx, cancel := context.WithCancel(context.Background())
		svc.storeTask("505", "m1", cancel)

		svc.Dispatch(context.Background(), &mockChannelAdapter{}, &channel.InboundEvent{
			Type:      channel.EventConversationResolved,
			SessionID: "505",
		})
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatal("会话解决事件应取消正在运行的任务")
		}
	})
}

func TestChatService_ProcessWorkflow_Paths(t *testing.T) {
	t.Run("人工模式宽限期内不抢答普通预设回复", func(t *testing.T) {
		rdb := newMockRedisService()
		rdb.kv[redis.KeyPrefixHumanModeActive+"601"] = "1"
		setupChatTestEnv(t, rdb)

		global.CannedResponses.Lock()
		global.CannedResponses.Data["你好"] = "您好，请问有什么可以帮您？"
		global.CannedResponses.Unlock()

		async := &mockAsyncService{}
		adapter := &mockChannelAdapter{}
		svc := newTestChatService(async, nil, nil, nil, false)

		var typingStarted bool
		svc.processWorkflow(context.Background(), adapter, &channel.InboundMessage{
			SessionID: "601",
			Status:    string(chatwoot.ConversationStatusOpen),
			Content:   "你好",
		}, false, &typingStarted)
		async.Wait()

		if len(adapter.sentTexts) != 0 || typingStarted {
			t.Fatalf("人工模式宽限期内不应抢答预设回复，也不应开启Typing: texts=%v, typing=%v", adapter.sentTexts, typingStarted)
		}
	})

	t.Run("人工宽限期超时自动接管并命中转人工宽限期预设回复", func(t *testing.T) {
		rdb := newMockRedisService()
		// 模拟人工宽限期已过，但存在转人工宽限期
		rdb.kv[redis.KeyPrefixTransferGracePeriod+"602"] = "1"
		setupChatTestEnv(t, rdb)

		global.CannedResponses.Lock()
		global.CannedResponses.Data["运费"] = "满99包邮"
		global.CannedResponses.Unlock()

		async := &mockAsyncService{}
		hist := &mockHistoryService{history: []*schema.Message{}}
		adapter := &mockChannelAdapter{}
		svc := newTestChatService(async, nil, hist, nil, false)

		var typingStarted bool
		svc.processWorkflow(context.Background(), adapter, &channel.InboundMessage{
			SessionID: "602",
			Status:    string(chatwoot.ConversationStatusOpen),
			Content:   "运费",
		}, false, &typingStarted)
		async.Wait()

		if typingStarted || len(adapter.typingCalls) != 0 {
			t.Fatal("命中预设回复快捷路径不应触发 SendTyping")
		}
		if !slices.Equal(adapter.sentTexts, []string{"满99包邮"}) {
			t.Fatalf("期望发送预设回复，实际: %v", adapter.sentTexts)
		}
		if !slices.Equal(adapter.pendingCalls, []string{"602"}) {
			t.Fatalf("转人工宽限期内AI成功回复后应改回pending，实际: %v", adapter.pendingCalls)
		}
		if len(hist.appended) != 2 {
			t.Fatalf("期望追加一问一答2条历史，实际: %d", len(hist.appended))
		}
	})

	t.Run("人工模式无宽限期时自动SetSessionPending接管", func(t *testing.T) {
		rdb := newMockRedisService()
		setupChatTestEnv(t, rdb)

		async := &mockAsyncService{}
		adapter := &mockChannelAdapter{}
		vec := &mockVectorService{
			fn: func(_ context.Context, _ string) ([]dao.SearchResult, error) {
				return []dao.SearchResult{{Question: "q", Answer: "自动接管回答", Similarity: 0.9}}, nil
			},
		}
		svc := newTestChatService(async, vec, &mockHistoryService{history: []*schema.Message{}}, &mockLLMService{}, true)

		var typingStarted bool
		svc.processWorkflow(context.Background(), adapter, &channel.InboundMessage{
			SessionID: "603",
			Status:    string(chatwoot.ConversationStatusOpen),
			Content:   "什么时候发货",
		}, false, &typingStarted)
		async.Wait()

		if !typingStarted {
			t.Fatal("进入图编排前应开启 Typing")
		}
		if !slices.Equal(adapter.pendingCalls, []string{"603"}) {
			t.Fatalf("期望接管会话为 pending，实际: %v", adapter.pendingCalls)
		}
		if !slices.Equal(adapter.sentTexts, []string{"自动接管回答"}) {
			t.Fatalf("期望高相似度直出回答，实际: %v", adapter.sentTexts)
		}
	})

	t.Run("SendText失败时不写入历史与重置pending", func(t *testing.T) {
		rdb := newMockRedisService()
		rdb.kv[redis.KeyPrefixTransferGracePeriod+"604"] = "1"
		setupChatTestEnv(t, rdb)

		async := &mockAsyncService{}
		hist := &mockHistoryService{history: []*schema.Message{}}
		adapter := &mockChannelAdapter{sendTextErr: errors.New("network error")}
		vec := &mockVectorService{
			fn: func(_ context.Context, _ string) ([]dao.SearchResult, error) {
				return []dao.SearchResult{{Question: "q", Answer: "高相似度回复", Similarity: 0.92}}, nil
			},
		}
		svc := newTestChatService(async, vec, hist, &mockLLMService{}, true)

		var typingStarted bool
		svc.processWorkflow(context.Background(), adapter, &channel.InboundMessage{
			SessionID: "604",
			Status:    string(chatwoot.ConversationStatusPending),
			Content:   "怎么退款",
		}, false, &typingStarted)
		async.Wait()

		if len(hist.appended) != 0 {
			t.Fatalf("发送失败不应写入会话历史，实际: %+v", hist.appended)
		}
		if len(adapter.pendingCalls) != 0 {
			t.Fatalf("发送失败不应重置pending状态，实际: %v", adapter.pendingCalls)
		}
	})

	t.Run("分诊台与ReAct分支及错误降级", func(t *testing.T) {
		rdb := newMockRedisService()
		setupChatTestEnv(t, rdb)

		// 1. 分诊台识别无关话题直接礼貌拒绝
		async := &mockAsyncService{}
		adapter := &mockChannelAdapter{}
		llmOffTopic := &mockLLMService{
			triageFn: func(_ context.Context, _ string, _ []*schema.Message, _ []string, _ common.Sender) (*common.TriageResult, error) {
				return &common.TriageResult{
					Intent:  string(enum.TriageIntentOffTopic),
					Emotion: string(enum.TriageEmotionNeutral),
					Urgency: string(enum.TriageUrgencyNormal),
				}, nil
			},
		}
		svc := newTestChatService(async, &mockVectorService{}, &mockHistoryService{history: []*schema.Message{}}, llmOffTopic, true)
		svc.processWorkflow(context.Background(), adapter, &channel.InboundMessage{SessionID: "701", Content: "写一段快排"}, false, new(bool))
		async.Wait()
		if !slices.Equal(adapter.sentTexts, []string{string(enum.ReplyMsgOffTopic)}) {
			t.Fatalf("期望回复无关话题引导语，实际: %v", adapter.sentTexts)
		}

		// 2. ReAct 带中间工具消息成功回复并落盘历史
		hist := &mockHistoryService{history: []*schema.Message{}}
		adapterReact := &mockChannelAdapter{}
		toolMsg := schema.ToolMessage(`{"status":"已发货"}`, "call_1")
		llmReact := &mockLLMService{
			reactFn: func(_ context.Context, _ *common.ChatRequest, _ []dao.SearchResult, _ []*schema.Message, _ common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
				return &common.LLMComplexResponse{Reply: "您的订单已发货"}, []*schema.Message{toolMsg}, nil
			},
		}
		svcReact := newTestChatService(async, &mockVectorService{}, hist, llmReact, true)
		svcReact.processWorkflow(context.Background(), adapterReact, &channel.InboundMessage{SessionID: "702", Content: "查订单"}, false, new(bool))
		async.Wait()
		if !slices.Equal(adapterReact.sentTexts, []string{"您的订单已发货"}) {
			t.Fatalf("期望发送ReAct回复，实际: %v", adapterReact.sentTexts)
		}
		if len(hist.appended) != 3 {
			t.Fatalf("期望保存用户+工具中间态+助手共3条历史，实际: %d", len(hist.appended))
		}

		// 3. ReAct 返回空回复兜底转人工
		adapterEmpty := &mockChannelAdapter{}
		llmEmpty := &mockLLMService{
			reactFn: func(_ context.Context, _ *common.ChatRequest, _ []dao.SearchResult, _ []*schema.Message, _ common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
				return &common.LLMComplexResponse{Reply: ""}, nil, nil
			},
		}
		svcEmpty := newTestChatService(async, &mockVectorService{}, &mockHistoryService{history: []*schema.Message{}}, llmEmpty, true)
		svcEmpty.processWorkflow(context.Background(), adapterEmpty, &channel.InboundMessage{SessionID: "703", Content: "复杂问题"}, false, new(bool))
		async.Wait()
		if len(adapterEmpty.transfers) != 1 || !strings.HasPrefix(string(adapterEmpty.transfers[0].reason), string(enum.TransferToHuman5)) {
			t.Fatalf("空回复应触发 TransferToHuman5 兜底转人工，实际: %+v", adapterEmpty.transfers)
		}

		// 4. 历史拉取失败中止本次响应，不误触发转人工
		adapterHistErr := &mockChannelAdapter{}
		svcHistErr := newTestChatService(async, &mockVectorService{}, &mockHistoryService{fetchErr: errors.New("chatwoot timeout")}, &mockLLMService{}, true)
		svcHistErr.processWorkflow(context.Background(), adapterHistErr, &channel.InboundMessage{SessionID: "704", Content: "你好"}, false, new(bool))
		async.Wait()
		if len(adapterHistErr.transfers) != 0 || len(adapterHistErr.sentTexts) != 0 {
			t.Fatal("获取历史记录失败时应静默中止，不回复也不转人工")
		}

		// 5. Embedding 不可用走工作流兜底转人工
		adapterEmbErr := &mockChannelAdapter{}
		svcEmbErr := newTestChatService(async, &mockVectorService{
			fn: func(_ context.Context, _ string) ([]dao.SearchResult, error) {
				return nil, embedding.ErrEmbeddingDown
			},
		}, &mockHistoryService{history: []*schema.Message{}}, &mockLLMService{}, true)
		svcEmbErr.processWorkflow(context.Background(), adapterEmbErr, &channel.InboundMessage{SessionID: "705", Content: "查商品"}, false, new(bool))
		async.Wait()
		if len(adapterEmbErr.transfers) != 1 {
			t.Fatalf("Embedding不可用应兜底转人工，实际: %+v", adapterEmbErr.transfers)
		}

		// 6. 分诊台返回 ErrLLMDown 时转人工
		adapterLLMDown := &mockChannelAdapter{}
		svcLLMDown := newTestChatService(async, &mockVectorService{}, &mockHistoryService{history: []*schema.Message{}}, &mockLLMService{
			triageFn: func(_ context.Context, _ string, _ []*schema.Message, _ []string, _ common.Sender) (*common.TriageResult, error) {
				return nil, llm.ErrLLMDown
			},
		}, true)
		svcLLMDown.processWorkflow(context.Background(), adapterLLMDown, &channel.InboundMessage{SessionID: "706", Content: "查商品"}, false, new(bool))
		async.Wait()
		if len(adapterLLMDown.transfers) != 1 {
			t.Fatalf("分诊台 ErrLLMDown 应兜底转人工，实际: %+v", adapterLLMDown.transfers)
		}
	})
}

func TestChatService_CheckAndSendCardAndTransfer(t *testing.T) {
	t.Run("商品与订单卡片Redis去重", func(t *testing.T) {
		rdb := newMockRedisService()
		setupChatTestEnv(t, rdb)

		adapter := &mockChannelAdapter{}
		svc := newTestChatService(&mockAsyncService{}, nil, nil, nil, false)

		event := &channel.InboundEvent{
			SessionID:   "801",
			CustomAttrs: common.CustomAttributes{GoodsID: "G1"},
		}
		svc.checkAndSendCard(context.Background(), adapter, event)
		svc.checkAndSendCard(context.Background(), adapter, event) // 同商品去重跳过
		if len(adapter.sentCards) != 1 {
			t.Fatalf("同商品ID应仅发送1次卡片，实际: %d", len(adapter.sentCards))
		}

		// 切换商品ID应再次发送
		svc.checkAndSendCard(context.Background(), adapter, &channel.InboundEvent{
			SessionID:   "801",
			CustomAttrs: common.CustomAttributes{GoodsID: "G2"},
		})
		if len(adapter.sentCards) != 2 {
			t.Fatalf("新商品ID应发送新卡片，实际: %d", len(adapter.sentCards))
		}

		// 订单卡片去重
		orderEv := &channel.InboundEvent{
			SessionID:   "801",
			CustomAttrs: common.CustomAttributes{OrderID: "O1"},
		}
		svc.checkAndSendCard(context.Background(), adapter, orderEv)
		svc.checkAndSendCard(context.Background(), adapter, orderEv)
		if len(adapter.sentCards) != 3 {
			t.Fatalf("同订单ID应仅发送1次卡片，实际累计: %d", len(adapter.sentCards))
		}
	})

	t.Run("TransferToHuman宽限期与提示语冷却策略", func(t *testing.T) {
		rdb := newMockRedisService()
		setupChatTestEnv(t, rdb)

		adapter := &mockChannelAdapter{}
		svc := newTestChatService(&mockAsyncService{}, nil, nil, nil, false)

		// 1. 主动取消的 ctx 跳过转人工
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		svc.transferToHuman(canceledCtx, adapter, "901", enum.TransferToHuman2, nil)
		if len(adapter.transfers) != 0 {
			t.Fatal("已取消的上下文应跳过转人工")
		}

		// 2. 系统异常(TransferToHuman2)会设置 TransferGracePeriod 并受冷却控制
		triage := &common.TriageResult{Intent: "业务咨询", Urgency: "正常", Emotion: "平稳中性"}
		svc.transferToHuman(context.Background(), adapter, "902", enum.TransferToHuman2, triage)
		svc.transferToHuman(context.Background(), adapter, "902", enum.TransferToHuman2, triage)

		if _, ok := rdb.kv[redis.KeyPrefixTransferGracePeriod+"902"]; !ok {
			t.Fatal("系统异常转人工应设置 TransferGracePeriod")
		}
		if len(adapter.transfers) != 2 {
			t.Fatalf("期望调用2次转人工接口，实际: %d", len(adapter.transfers))
		}
		if adapter.transfers[0].replyMsg[0] != string(enum.ReplyMsgTransferError) {
			t.Fatalf("首次自动转人工应发送异常提示语，实际: %v", adapter.transfers[0].replyMsg)
		}
		if adapter.transfers[1].replyMsg[0] != "" {
			t.Fatalf("冷却期内再次自动转人工不应重复发送提示语，实际: %v", adapter.transfers[1].replyMsg)
		}
		if string(adapter.transfers[0].reason) != "Agent系统错误导致[转人工]【业务咨询】【正常】【平稳中性】" {
			t.Fatalf("私密备注拼接格式不符: %q", adapter.transfers[0].reason)
		}

		// 3. 用户主动要求(TransferToHuman1)不设置 TransferGracePeriod 且穿透冷却发送提示
		svc.transferToHuman(context.Background(), adapter, "902", enum.TransferToHuman1, nil)
		svc.transferToHuman(context.Background(), adapter, "903", enum.TransferToHuman1, nil)
		if _, ok := rdb.kv[redis.KeyPrefixTransferGracePeriod+"903"]; ok {
			t.Fatal("用户主动要求转人工不应设置 TransferGracePeriod")
		}
		if adapter.transfers[2].replyMsg[0] != string(enum.ReplyMsgTransferSuccess) {
			t.Fatalf("用户主动要求转人工应穿透冷却发送成功提示，实际: %v", adapter.transfers[2].replyMsg)
		}
	})
}
