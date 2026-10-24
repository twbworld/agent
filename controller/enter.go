package controller

import "github.com/twbworld/agent/controller/user"
import "github.com/twbworld/agent/controller/admin"

var (
	User  user.ApiGroup  //用户前台
	Admin admin.ApiGroup //管理后台
)
