package initialize

import (
	"cmp"
	"context"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/task"
)

// DefaultCronJobTimeout 默认定时任务超时时间
const DefaultCronJobTimeout = 5 * time.Minute

func (i *Initializer) timerStart(taskManager *task.Manager) error {
	i.cron = cron.New([]cron.Option{
		cron.WithLocation(global.Tz),
		cron.WithChain(cron.Recover(cron.DefaultLogger)),
	}...)

	// 每天凌晨1点执行，作为兜底
	if err := i.startCronJob(taskManager.KeywordReloader, "0 1 * * *"); err != nil {
		return err
	}

	if len(global.Config().MCPServers) > 0 {
		if err := i.startCronJob(func(ctx context.Context) error { return taskManager.MCPCapabilitiesReloader(ctx) }, "*/30 * * * *", 1*time.Minute); err != nil {
			return err
		}
	}

	if err := i.startCronJob(taskManager.CleanUpLogs, "0 3 * * *"); err != nil {
		return err
	}

	i.cron.Start() //已含协程
	global.Log.Infoln("定时器启动成功")
	return nil
}

func (i *Initializer) timerStop() {
	if i.cron != nil {
		i.cron.Stop()
	}
}

// 启动一个新的定时任务
func (i *Initializer) startCronJob(task func(ctx context.Context) error, schedule string, timeouts ...time.Duration) error {
	timeout := cmp.Or(append(timeouts, DefaultCronJobTimeout)...)
	_, err := i.cron.AddFunc(schedule, func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		if err := task(ctx); err != nil {
			global.Log.Errorf("定时任务执行失败 [%s]: %v", schedule, err)
		}
	})
	return err
}
