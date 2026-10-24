package database

import (
	"context"

	"github.com/jmoiron/sqlx"
)

// Service 数据库驱动统一抽象接口
type Service interface {
	DB() *sqlx.DB
	CreateTable(ctx context.Context) error
	Version() string
	CanLock() bool
	Close() error
}
