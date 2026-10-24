package notify

import tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"

// Service 消息通知通用接口
// 提示: 未来若接入钉钉/飞书, 可将 tg.Chattable 替换为更通用的 any 或自定义结构, 消除强耦合
type Service interface {
	Send(text string) error
	//SendRaw 发送 TG 原生高级消息(含Inline键盘菜单等)
	SendRaw(msg tg.Chattable) error
	Clear() error
}
