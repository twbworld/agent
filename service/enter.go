package service

import (
	"github.com/twbworld/agent/service/admin"
	"github.com/twbworld/agent/service/common"
	"github.com/twbworld/agent/service/user"
)

var (
	User   user.ServiceGroup
	Admin  admin.ServiceGroup
	Common common.ServiceGroup
)
