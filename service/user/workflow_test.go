package user

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/embedding"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
)

// --- workflow_test 专用 Mock 与辅助工具 ---

type wfMockVectorService struct {
	searchFn func(ctx context.Context, query string) ([]dao.SearchResult, error)
}

func (m *wfMockVectorService) Search(ctx context.Context, query string) ([]dao.SearchResult, error) {
	if m.searchFn != nil {
		return m.searchFn(ctx, query)
	}
	return nil, nil
}

type wfMockHistoryService struct {
	getOrFetchFn func(ctx context.Context, sessionID string, fetcher func(ctx context.Context) ([]*schema.Message, error), forceFetch ...bool) ([]*schema.Message, error)
}

func (m *wfMockHistoryService) GetOrFetch(ctx context.Context, sessionID string, fetcher func(ctx context.Context) ([]*schema.Message, error), forceFetch ...bool) ([]*schema.Message, error) {
	if m.getOrFetchFn != nil {
		return m.getOrFetchFn(ctx, sessionID, fetcher, forceFetch...)
	}
	if fetcher != nil {
		return fetcher(ctx)
	}
	return nil, nil
}

func (m *wfMockHistoryService) Append(context.Context, string, ...*schema.Message) error { return nil }
func (m *wfMockHistoryService) AppendIfExists(context.Context, string, ...*schema.Message) (bool, error) {
	return false, nil
}
func (m *wfMockHistoryService) Set(context.Context, string, []*schema.Message) error { return nil }

type wfMockLLMService struct {
	triageFn func(ctx context.Context, content string, history []*schema.Message, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error)
	reactFn  func(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []*schema.Message, sender common.Sender) (*common.LLMComplexResponse, []*schema.Message, error)
}

func (m *wfMockLLMService) Triage(ctx context.Context, content string, history []*schema.Message, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error) {
	if m.triageFn != nil {
		return m.triageFn(ctx, content, history, retrievedQuestions, sender)
	}
	return &common.TriageResult{
		Intent:  string(enum.TriageIntentBusiness),
		Emotion: string(enum.TriageEmotionNeutral),
		Urgency: string(enum.TriageUrgencyNormal),
	}, nil
}

func (m *wfMockLLMService) RunReActLoop(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []*schema.Message, sender common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
	if m.reactFn != nil {
		return m.reactFn(ctx, req, referenceDocs, history, sender)
	}
	return &common.LLMComplexResponse{Reply: "默认回复"}, nil, nil
}

func newSilentLogger() *logrus.Logger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l
}

func setupWorkflowTestConfig(t *testing.T, cfg *config.Config) {
	t.Helper()
	oldCfg := global.Config()
	oldLog := global.Log

	global.InitConfig(cfg)
	global.Log = newSilentLogger()

	t.Cleanup(func() {
		global.InitConfig(oldCfg)
		global.Log = oldLog
	})
}

func newDefaultWorkflowConfig() *config.Config {
	return &config.Config{
		LLM: config.LLMs{
			Triage: config.LLM{
				// 默认置 0 避免测试受额外子超时干扰，超时分支单独覆盖
				// 结构体未设置字段保持零值
			},
		},
		Ai: config.Ai{
			VectorSimilarityThreshold: 0.85,
			VectorSearchMinSimilarity: 0.60,
			TriageContextQuestions:    new(uint(2)),
			TriageMaxHistoryRounds:    new(uint(2)),
			ChatMaxHistoryRounds:      new(uint(2)),
			SummarizationEnabled:      new(false),
		},
	}
}

func newTestWorkflowChatService(vec VectorService, hist HistoryService, llmSvc LLMService, llmEnabled bool) *chatService {
	s := &chatService{
		vector:       vec,
		history:      hist,
		llm:          llmSvc,
		llmAvailable: func() bool { return llmEnabled },
	}
	s.workflowOnce = sync.OnceValues(s.buildWorkflowGraph)
	return s
}

func makeRoundHistory(rounds int) []*schema.Message {
	msgs := make([]*schema.Message, 0, rounds*2)
	for i := range rounds {
		msgs = append(msgs,
			schema.UserMessage("用户提问"+string(rune('A'+i))),
			schema.AssistantMessage("客服回答"+string(rune('A'+i)), nil),
		)
	}
	return msgs
}

// --- 测试用例 ---

func TestWorkflow_VectorHighConfidenceDirectReply(t *testing.T) {
	setupWorkflowTestConfig(t, newDefaultWorkflowConfig())

	var historyCalled, triageCalled, reactCalled atomic.Bool
	svc := newTestWorkflowChatService(
		&wfMockVectorService{
			searchFn: func(_ context.Context, query string) ([]dao.SearchResult, error) {
				if query != "什么时候发货" {
					t.Fatalf("unexpected query: %s", query)
				}
				return []dao.SearchResult{
					{Question: "发货时间", Answer: "下单后48小时内发货", Similarity: 0.90, SourceID: 1},
					{Question: "快递公司", Answer: "默认顺丰", Similarity: 0.70, SourceID: 2},
				}, nil
			},
		},
		&wfMockHistoryService{
			getOrFetchFn: func(_ context.Context, _ string, _ func(context.Context) ([]*schema.Message, error), _ ...bool) ([]*schema.Message, error) {
				historyCalled.Store(true)
				return nil, nil
			},
		},
		&wfMockLLMService{
			triageFn: func(context.Context, string, []*schema.Message, []string, common.Sender) (*common.TriageResult, error) {
				triageCalled.Store(true)
				return nil, nil
			},
			reactFn: func(context.Context, *common.ChatRequest, []dao.SearchResult, []*schema.Message, common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
				reactCalled.Store(true)
				return nil, nil, nil
			},
		},
		true,
	)

	out, err := svc.executeWorkflow(context.Background(), WorkflowInput{
		SessionID: "101",
		Content:   "什么时候发货",
	})
	if err != nil {
		t.Fatalf("executeWorkflow failed: %v", err)
	}
	if out.Action != workflowActionReply || out.Reply != "下单后48小时内发货" || !out.ResetPending {
		t.Fatalf("unexpected output: %+v", out)
	}
	if !historyCalled.Load() {
		t.Fatal("expected concurrent fetch_history node to run")
	}
	if triageCalled.Load() || reactCalled.Load() {
		t.Fatal("expected high similarity hit to skip triage and react agent")
	}
}

func TestWorkflow_VectorDegradation(t *testing.T) {
	setupWorkflowTestConfig(t, newDefaultWorkflowConfig())

	t.Run("非中断型检索失败降级放行", func(t *testing.T) {
		svc := newTestWorkflowChatService(
			&wfMockVectorService{
				searchFn: func(context.Context, string) ([]dao.SearchResult, error) {
					return nil, errors.New("qdrant timeout")
				},
			},
			&wfMockHistoryService{},
			&wfMockLLMService{
				reactFn: func(_ context.Context, _ *common.ChatRequest, docs []dao.SearchResult, _ []*schema.Message, _ common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
					if len(docs) != 0 {
						t.Fatalf("expected empty ref docs on vector degradation, got %d", len(docs))
					}
					return &common.LLMComplexResponse{Reply: "降级后正常回复"}, nil, nil
				},
			},
			true,
		)

		out, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "102", Content: "查物流"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Action != workflowActionReply || out.Reply != "降级后正常回复" {
			t.Fatalf("unexpected output: %+v", out)
		}
	})

	t.Run("Embedding服务中断错误阻断执行", func(t *testing.T) {
		svc := newTestWorkflowChatService(
			&wfMockVectorService{
				searchFn: func(context.Context, string) ([]dao.SearchResult, error) {
					return nil, embedding.ErrEmbeddingDown
				},
			},
			&wfMockHistoryService{},
			&wfMockLLMService{},
			true,
		)

		_, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "103", Content: "查物流"})
		if !errors.Is(err, embedding.ErrEmbeddingDown) {
			t.Fatalf("expected ErrEmbeddingDown, got %v", err)
		}
	})

	t.Run("VectorService为nil时安全跳过", func(t *testing.T) {
		svc := newTestWorkflowChatService(nil, &wfMockHistoryService{}, &wfMockLLMService{
			reactFn: func(context.Context, *common.ChatRequest, []dao.SearchResult, []*schema.Message, common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
				return &common.LLMComplexResponse{Reply: "无向量检索回复"}, nil, nil
			},
		}, true)

		out, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "104", Content: "你好"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Action != workflowActionReply || out.Reply != "无向量检索回复" {
			t.Fatalf("unexpected output: %+v", out)
		}
	})
}

func TestWorkflow_FetchHistoryErrorsAndFallback(t *testing.T) {
	setupWorkflowTestConfig(t, newDefaultWorkflowConfig())

	t.Run("拉取历史失败返回errHistoryFetch", func(t *testing.T) {
		svc := newTestWorkflowChatService(
			&wfMockVectorService{},
			&wfMockHistoryService{
				getOrFetchFn: func(context.Context, string, func(context.Context) ([]*schema.Message, error), ...bool) ([]*schema.Message, error) {
					return nil, errors.New("chatwoot api 500")
				},
			},
			&wfMockLLMService{},
			true,
		)

		_, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "201", Content: "你好"})
		if !errors.Is(err, errHistoryFetch) {
			t.Fatalf("expected errHistoryFetch, got %v", err)
		}
	})

	t.Run("拉取历史被取消透传Canceled", func(t *testing.T) {
		svc := newTestWorkflowChatService(
			&wfMockVectorService{},
			&wfMockHistoryService{
				getOrFetchFn: func(context.Context, string, func(context.Context) ([]*schema.Message, error), ...bool) ([]*schema.Message, error) {
					return nil, context.Canceled
				},
			},
			&wfMockLLMService{},
			true,
		)

		_, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "202", Content: "你好"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("FetchHistory为nil时自动兜底", func(t *testing.T) {
		svc := newTestWorkflowChatService(
			&wfMockVectorService{},
			&wfMockHistoryService{},
			&wfMockLLMService{},
			true,
		)

		out, err := svc.executeWorkflow(context.Background(), WorkflowInput{
			SessionID:    "203",
			Content:      "你好",
			FetchHistory: nil,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Action != workflowActionReply {
			t.Fatalf("expected reply action, got %+v", out)
		}
	})

	t.Run("剥离末尾重复的当前用户消息并透传UserMsgCached", func(t *testing.T) {
		var gotTriageHistLen, gotReactHistLen int
		svc := newTestWorkflowChatService(
			&wfMockVectorService{},
			&wfMockHistoryService{
				getOrFetchFn: func(context.Context, string, func(context.Context) ([]*schema.Message, error), ...bool) ([]*schema.Message, error) {
					return []*schema.Message{
						schema.UserMessage("上一句"),
						schema.AssistantMessage("上一句回复", nil),
						schema.UserMessage("当前问题"),
					}, nil
				},
			},
			&wfMockLLMService{
				triageFn: func(_ context.Context, _ string, h []*schema.Message, _ []string, _ common.Sender) (*common.TriageResult, error) {
					gotTriageHistLen = len(h)
					return &common.TriageResult{
						Intent:  string(enum.TriageIntentBusiness),
						Emotion: string(enum.TriageEmotionNeutral),
						Urgency: string(enum.TriageUrgencyNormal),
					}, nil
				},
				reactFn: func(_ context.Context, _ *common.ChatRequest, _ []dao.SearchResult, h []*schema.Message, _ common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
					gotReactHistLen = len(h)
					return &common.LLMComplexResponse{Reply: "ok"}, nil, nil
				},
			},
			true,
		)

		out, err := svc.executeWorkflow(context.Background(), WorkflowInput{
			SessionID: "204",
			Content:   "当前问题",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !out.UserMsgCached {
			t.Fatal("expected out.UserMsgCached to be true")
		}
		if gotTriageHistLen != 2 || gotReactHistLen != 2 {
			t.Fatalf("expected stripped history len 2, got triage=%d react=%d", gotTriageHistLen, gotReactHistLen)
		}
	})
}

func TestWorkflow_PrepareContextRules(t *testing.T) {
	t.Run("LLM未启用时平滑转人工", func(t *testing.T) {
		setupWorkflowTestConfig(t, newDefaultWorkflowConfig())
		svc := newTestWorkflowChatService(&wfMockVectorService{}, &wfMockHistoryService{}, nil, false)

		out, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "301", Content: "人工"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Action != workflowActionTransfer ||
			out.TransferReason != enum.TransferToHuman2 ||
			out.TransferReply != string(enum.ReplyMsgTransferError) {
			t.Fatalf("unexpected transfer output: %+v", out)
		}
	})

	t.Run("关闭自动摘要时按轮次截断且正确过滤RAG候选集", func(t *testing.T) {
		cfg := newDefaultWorkflowConfig()
		cfg.Ai.SummarizationEnabled = new(false)
		cfg.Ai.ChatMaxHistoryRounds = new(uint(2))
		cfg.Ai.TriageMaxHistoryRounds = new(uint(1))
		cfg.Ai.VectorSearchMinSimilarity = 0.65
		cfg.Ai.TriageContextQuestions = new(uint(1))
		setupWorkflowTestConfig(t, cfg)

		fullHistory := makeRoundHistory(4) // 8 条消息（4轮）

		var gotTriageHistLen int
		var gotTriageQuestions []string
		var gotReactHistLen int
		var gotReactRefDocs []dao.SearchResult

		svc := newTestWorkflowChatService(
			&wfMockVectorService{
				searchFn: func(context.Context, string) ([]dao.SearchResult, error) {
					return []dao.SearchResult{
						{Question: "Q1", Answer: "A1", Similarity: 0.80},
						{Question: "Q2", Answer: "A2", Similarity: 0.70},
						{Question: "Q3", Answer: "A3", Similarity: 0.50}, // 低于 0.65，应被过滤
					}, nil
				},
			},
			&wfMockHistoryService{
				getOrFetchFn: func(context.Context, string, func(context.Context) ([]*schema.Message, error), ...bool) ([]*schema.Message, error) {
					return fullHistory, nil
				},
			},
			&wfMockLLMService{
				triageFn: func(_ context.Context, _ string, h []*schema.Message, qs []string, _ common.Sender) (*common.TriageResult, error) {
					gotTriageHistLen = len(h)
					gotTriageQuestions = qs
					return &common.TriageResult{
						Intent:  string(enum.TriageIntentBusiness),
						Emotion: string(enum.TriageEmotionNeutral),
						Urgency: string(enum.TriageUrgencyNormal),
					}, nil
				},
				reactFn: func(_ context.Context, _ *common.ChatRequest, docs []dao.SearchResult, h []*schema.Message, _ common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
					gotReactRefDocs = docs
					gotReactHistLen = len(h)
					return &common.LLMComplexResponse{Reply: "ok"}, nil, nil
				},
			},
			true,
		)

		_, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "302", Content: "问个问题"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotTriageHistLen != 2 { // 1 轮 = 2 条
			t.Fatalf("expected triage history len 2, got %d", gotTriageHistLen)
		}
		if len(gotTriageQuestions) != 1 || gotTriageQuestions[0] != "Q1" {
			t.Fatalf("expected triage questions [Q1], got %v", gotTriageQuestions)
		}
		if gotReactHistLen != 4 { // 2 轮 = 4 条
			t.Fatalf("expected react history len 4, got %d", gotReactHistLen)
		}
		if len(gotReactRefDocs) != 2 { // Q1, Q2
			t.Fatalf("expected 2 ref docs >= 0.65, got %d", len(gotReactRefDocs))
		}
	})

	t.Run("开启自动摘要时保留完整历史交由ADK处理", func(t *testing.T) {
		cfg := newDefaultWorkflowConfig()
		cfg.Ai.SummarizationEnabled = new(true)
		cfg.Ai.ChatMaxHistoryRounds = new(uint(1))
		setupWorkflowTestConfig(t, cfg)

		fullHistory := makeRoundHistory(4) // 8 条
		var gotReactHistLen int

		svc := newTestWorkflowChatService(
			&wfMockVectorService{},
			&wfMockHistoryService{
				getOrFetchFn: func(context.Context, string, func(context.Context) ([]*schema.Message, error), ...bool) ([]*schema.Message, error) {
					return fullHistory, nil
				},
			},
			&wfMockLLMService{
				reactFn: func(_ context.Context, _ *common.ChatRequest, _ []dao.SearchResult, h []*schema.Message, _ common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
					gotReactHistLen = len(h)
					return &common.LLMComplexResponse{Reply: "ok"}, nil, nil
				},
			},
			true,
		)

		_, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "303", Content: "继续聊"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotReactHistLen != 8 {
			t.Fatalf("expected full history (8 msgs) when summarization enabled, got %d", gotReactHistLen)
		}
	})
}

func TestWorkflow_TriageRouting(t *testing.T) {
	setupWorkflowTestConfig(t, newDefaultWorkflowConfig())

	baseDocs := []dao.SearchResult{
		{Question: "运费怎么算", Answer: "满99包邮", Similarity: 0.78},
		{Question: "支持退货吗", Answer: "支持7天无理由退货", Similarity: 0.72},
	}

	tests := []struct {
		name           string
		triageRes      *common.TriageResult
		triageErr      error
		wantAction     workflowAction
		wantReply      string
		wantReason     enum.TransferToHuman
		wantReset      bool
		wantNoCancel   bool
		wantReActCalls int
	}{
		{
			name: "明确要求转人工",
			triageRes: &common.TriageResult{
				Intent:  string(enum.TriageIntentRequestHuman),
				Emotion: string(enum.TriageEmotionNeutral),
				Urgency: string(enum.TriageUrgencyNormal),
			},
			wantAction: workflowActionTransfer,
			wantReason: enum.TransferToHuman1,
		},
		{
			name: "用户负向激动情绪转人工",
			triageRes: &common.TriageResult{
				Intent:  string(enum.TriageIntentBusiness),
				Emotion: string(enum.TriageEmotionNegative),
				Urgency: string(enum.TriageUrgencyNormal),
			},
			wantAction: workflowActionTransfer,
			wantReason: enum.TransferToHuman4,
		},
		{
			name: "高紧急度转人工",
			triageRes: &common.TriageResult{
				Intent:  string(enum.TriageIntentBusiness),
				Emotion: string(enum.TriageEmotionNeutral),
				Urgency: string(enum.TriageUrgencyHigh),
			},
			wantAction: workflowActionTransfer,
			wantReason: enum.TransferToHuman6,
		},
		{
			name: "无关话题拦截直接回复",
			triageRes: &common.TriageResult{
				Intent:  string(enum.TriageIntentOffTopic),
				Emotion: string(enum.TriageEmotionNeutral),
				Urgency: string(enum.TriageUrgencyNormal),
			},
			wantAction: workflowActionReply,
			wantReply:  string(enum.ReplyMsgOffTopic),
			wantReset:  false,
		},
		{
			name: "分诊台置信命中第2个参考问题直接回复",
			triageRes: &common.TriageResult{
				Intent:               string(enum.TriageIntentBusiness),
				Emotion:              string(enum.TriageEmotionPositive),
				Urgency:              string(enum.TriageUrgencyNormal),
				MatchedQuestionIndex: 2,
			},
			wantAction: workflowActionReply,
			wantReply:  "支持7天无理由退货",
			wantReset:  true,
		},
		{
			name: "分诊索引越界放行给ReAct",
			triageRes: &common.TriageResult{
				Intent:               string(enum.TriageIntentBusiness),
				Emotion:              string(enum.TriageEmotionNeutral),
				Urgency:              string(enum.TriageUrgencyNormal),
				MatchedQuestionIndex: 99,
			},
			wantAction:     workflowActionReply,
			wantReply:      "ReAct回答",
			wantReset:      true,
			wantReActCalls: 1,
		},
		{
			name:         "分诊模型宕机平滑转人工",
			triageErr:    llm.ErrLLMDown,
			wantAction:   workflowActionTransfer,
			wantReason:   enum.TransferToHuman2,
			wantNoCancel: true,
		},
		{
			name:           "分诊解析或局部超时异常降级继续走ReAct",
			triageErr:      errors.New("json unmarshal failed"),
			wantAction:     workflowActionReply,
			wantReply:      "ReAct回答",
			wantReset:      true,
			wantReActCalls: 1,
		},
		{
			name:           "分诊台自身超时(DeadlineExceeded)降级继续走ReAct",
			triageErr:      context.DeadlineExceeded,
			wantAction:     workflowActionReply,
			wantReply:      "ReAct回答",
			wantReset:      true,
			wantReActCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reactCalls atomic.Int32
			svc := newTestWorkflowChatService(
				&wfMockVectorService{
					searchFn: func(context.Context, string) ([]dao.SearchResult, error) {
						return baseDocs, nil
					},
				},
				&wfMockHistoryService{},
				&wfMockLLMService{
					triageFn: func(context.Context, string, []*schema.Message, []string, common.Sender) (*common.TriageResult, error) {
						return tt.triageRes, tt.triageErr
					},
					reactFn: func(context.Context, *common.ChatRequest, []dao.SearchResult, []*schema.Message, common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
						reactCalls.Add(1)
						return &common.LLMComplexResponse{Reply: "ReAct回答"}, nil, nil
					},
				},
				true,
			)

			out, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "401", Content: "咨询"})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if out.Action != tt.wantAction {
				t.Fatalf("want action %v, got %v", tt.wantAction, out.Action)
			}
			if out.Reply != tt.wantReply {
				t.Fatalf("want reply %q, got %q", tt.wantReply, out.Reply)
			}
			if out.TransferReason != tt.wantReason {
				t.Fatalf("want transfer reason %q, got %q", tt.wantReason, out.TransferReason)
			}
			if out.ResetPending != tt.wantReset {
				t.Fatalf("want resetPending %v, got %v", tt.wantReset, out.ResetPending)
			}
			if out.UseWithoutCancel != tt.wantNoCancel {
				t.Fatalf("want useWithoutCancel %v, got %v", tt.wantNoCancel, out.UseWithoutCancel)
			}
			if int(reactCalls.Load()) != tt.wantReActCalls {
				t.Fatalf("want react calls %d, got %d", tt.wantReActCalls, reactCalls.Load())
			}
		})
	}

	t.Run("分诊被主动取消返回错误", func(t *testing.T) {
		var reactCalls atomic.Int32
		svc := newTestWorkflowChatService(
			&wfMockVectorService{},
			&wfMockHistoryService{},
			&wfMockLLMService{
				triageFn: func(context.Context, string, []*schema.Message, []string, common.Sender) (*common.TriageResult, error) {
					return nil, context.Canceled
				},
				reactFn: func(context.Context, *common.ChatRequest, []dao.SearchResult, []*schema.Message, common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
					reactCalls.Add(1)
					return &common.LLMComplexResponse{Reply: "should not reach"}, nil, nil
				},
			},
			true,
		)

		_, err := svc.executeWorkflow(context.Background(), WorkflowInput{SessionID: "402", Content: "取消测试"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if reactCalls.Load() != 0 {
			t.Fatal("react agent should not be called after triage cancellation")
		}
	})
}

func TestWorkflow_ReActOutcomes(t *testing.T) {
	setupWorkflowTestConfig(t, newDefaultWorkflowConfig())

	triageBiz := &common.TriageResult{
		Intent:  string(enum.TriageIntentBusiness),
		Emotion: string(enum.TriageEmotionNeutral),
		Urgency: string(enum.TriageUrgencyNormal),
	}
	interMsg := schema.ToolMessage("订单已签收", "call_1")

	tests := []struct {
		name           string
		sessionID      string
		reactResp      *common.LLMComplexResponse
		reactInterm    []*schema.Message
		reactErr       error
		wantAction     workflowAction
		wantReply      string
		wantReason     enum.TransferToHuman
		wantReset      bool
		wantNoCancel   bool
		wantIntermLen  int
		wantConvIDUint uint
	}{
		{
			name:           "正常回复透传中间消息与Triage上下文",
			sessionID:      "9527",
			reactResp:      &common.LLMComplexResponse{Reply: "您的订单已签收"},
			reactInterm:    []*schema.Message{interMsg},
			wantAction:     workflowActionReply,
			wantReply:      "您的订单已签收",
			wantReset:      true,
			wantIntermLen:  1,
			wantConvIDUint: 9527,
		},
		{
			name:       "ReAct主动调用转人工指定原因",
			sessionID:  "9528",
			reactResp:  &common.LLMComplexResponse{TransferToHuman: true, TransferReason: enum.TransferToHuman6},
			wantAction: workflowActionTransfer,
			wantReason: enum.TransferToHuman6,
		},
		{
			name:       "ReAct主动转人工原因空缺时兜底TransferToHuman5",
			sessionID:  "9529",
			reactResp:  &common.LLMComplexResponse{TransferToHuman: true},
			wantAction: workflowActionTransfer,
			wantReason: enum.TransferToHuman5,
		},
		{
			name:         "LLM返回空回复兜底转人工",
			sessionID:    "9530",
			reactResp:    &common.LLMComplexResponse{Reply: ""},
			wantAction:   workflowActionTransfer,
			wantReason:   enum.TransferToHuman5,
			wantNoCancel: true,
		},
		{
			name:         "LLM返回nil响应兜底转人工",
			sessionID:    "9531",
			reactResp:    nil,
			wantAction:   workflowActionTransfer,
			wantReason:   enum.TransferToHuman5,
			wantNoCancel: true,
		},
		{
			name:         "LLM执行报错兜底转人工",
			sessionID:    "9532",
			reactErr:     errors.New("upstream 502"),
			wantAction:   workflowActionTransfer,
			wantReason:   enum.TransferToHuman2,
			wantNoCancel: true,
		},
		{
			name:       "新消息抢占取消时静默Abort不发错误转人工",
			sessionID:  "9533",
			reactErr:   context.Canceled,
			wantAction: workflowActionAbort,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotConvID uint
			svc := newTestWorkflowChatService(
				&wfMockVectorService{},
				&wfMockHistoryService{},
				&wfMockLLMService{
					triageFn: func(context.Context, string, []*schema.Message, []string, common.Sender) (*common.TriageResult, error) {
						return triageBiz, nil
					},
					reactFn: func(_ context.Context, req *common.ChatRequest, _ []dao.SearchResult, _ []*schema.Message, _ common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
						gotConvID = req.Conversation.ID
						return tt.reactResp, tt.reactInterm, tt.reactErr
					},
				},
				true,
			)

			out, err := svc.executeWorkflow(context.Background(), WorkflowInput{
				SessionID: tt.sessionID,
				Content:   "测试消息",
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantConvIDUint != 0 && gotConvID != tt.wantConvIDUint {
				t.Fatalf("want convID %d, got %d", tt.wantConvIDUint, gotConvID)
			}
			if out.Action != tt.wantAction {
				t.Fatalf("want action %v, got %v", tt.wantAction, out.Action)
			}
			if out.Reply != tt.wantReply {
				t.Fatalf("want reply %q, got %q", tt.wantReply, out.Reply)
			}
			if out.TransferReason != tt.wantReason {
				t.Fatalf("want transfer reason %q, got %q", tt.wantReason, out.TransferReason)
			}
			if out.ResetPending != tt.wantReset {
				t.Fatalf("want resetPending %v, got %v", tt.wantReset, out.ResetPending)
			}
			if out.UseWithoutCancel != tt.wantNoCancel {
				t.Fatalf("want useWithoutCancel %v, got %v", tt.wantNoCancel, out.UseWithoutCancel)
			}
			if len(out.Intermediates) != tt.wantIntermLen {
				t.Fatalf("want intermediates len %d, got %d", tt.wantIntermLen, len(out.Intermediates))
			}
			if out.Action == workflowActionAbort {
				if out.Triage != nil {
					t.Fatalf("expected nil triage on abort, got %+v", out.Triage)
				}
			} else if out.Triage != triageBiz {
				t.Fatalf("expected triage result preserved, got %+v", out.Triage)
			}
		})
	}
}
