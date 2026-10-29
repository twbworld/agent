package admin

import (
	"encoding/json/v2"

	"github.com/gin-gonic/gin"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/notify"
	"github.com/twbworld/agent/service/common"
)

type BotService interface {
	Webhook(ctx *gin.Context) error
}

type botService struct {
	async    common.AsyncService
	notifier notify.Service
}

type handler struct {
	*botService
	update *tg.Update
}

func NewBotService(async common.AsyncService, notifier notify.Service) BotService {
	return &botService{
		async:    async,
		notifier: notifier,
	}
}

func (t *botService) Webhook(ctx *gin.Context) error {
	update := new(tg.Update)
	if err := json.UnmarshalRead(ctx.Request.Body, update); err != nil {
		return err
	}

	//为避免高并发的数据覆盖, 每个请求都构建新的handler
	handler := &handler{
		botService: t,
		update:     update,
	}
	return handler.handle()
}

func (c *handler) handle() error {
	if c.update == nil || c.update.Message == nil || c.update.Message.Chat == nil {
		return nil
	}

	msg := tg.NewMessage(c.update.Message.Chat.ID, "")
	// ReplyKeyboard位于输入框下的按钮
	msg.Text, msg.ReplyMarkup, msg.ReplyMarkup = "**Bot服务暂停**", "MarkdownV2", tg.NewReplyKeyboard(
		tg.NewKeyboardButtonRow(
			tg.NewKeyboardButton("/start"),
		),
	)
	c.async.GoSafe(func() {
		if err := c.notifier.SendRaw(msg); err != nil {
			global.Log.Errorf("发送信息错误[iryetjijghj]: %v", err)
		}
	})

	return nil
}
