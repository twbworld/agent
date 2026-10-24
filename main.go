package main

import (
	"context"
	"fmt"
	"time"

	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/initialize"
	"github.com/twbworld/agent/task"
)

func main() {
	startTime := time.Now()
	taskManager := task.NewManager()
	initSvc := initialize.New(taskManager)

	if err := initSvc.InitTz(); err != nil {
		panic(fmt.Sprintf("初始化时区失败: %v", err))
	}

	if err := initSvc.InitAppLog(); err != nil {
		panic(fmt.Sprintf("初始化日志失败[fbvk89]: %v", err))
	}

	defer initSvc.Close()

	defer func() {
		if p := recover(); p != nil {
			global.Log.Errorln(p)
		}
	}()

	ctxInit, cancelInit := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancelInit()

	if err := initSvc.Run(ctxInit); err != nil {
		global.Log.Errorf("关键服务初始化失败，程序终止: %v", err)
		return
	}

	if initialize.Act != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := initSvc.Action(ctx, initialize.Act, taskManager); err != nil {
			global.Log.Errorf("后台任务 '%s' 执行失败: %v", initialize.Act, err)
		} else {
			global.Log.Infof("后台任务 '%s' 执行成功", initialize.Act)
		}
		return
	}

	initialize.Start(ctxInit, initSvc, taskManager, startTime)
}
