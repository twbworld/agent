package dao

import (
	"context"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
)

//PS:使用Get()需考虑sql.ErrNoRows的情况

var (
	DB      *sqlx.DB
	CanLock bool     //是否支持锁(FOR UPDATE)
	App     *DBGroup = new(DBGroup)
)

type DBGroup struct {
	KeywordsDB
	VectorDB
	UsersDB
}

func Tx(ctx context.Context, fc func(tx *sqlx.Tx) error) (err error) {
	if DB == nil {
		return errors.New("数据库服务未初始化或未启用")
	}

	tx, err := DB.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("系统错误(开启事务失败): %w", err)
	}

	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
			panic(r) // 保留 Panic 原味抛出
		} else if err != nil {
			tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	err = fc(tx)
	return
}
