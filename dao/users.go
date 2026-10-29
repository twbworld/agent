package dao

import (
	"errors"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/twbworld/agent/model/db"
)

type UsersDB struct{}

func (u *UsersDB) GetUserByUserName(users *[]db.Users, username string, tx ...*sqlx.Tx) error {
	return App.SelectWhere(users, "`username` = ? AND `deleted_at` = 0", []any{username}, tx...)
}

func (u *UsersDB) UpdateUsers(user *db.Users, tx *sqlx.Tx) (err error) {
	if tx == nil {
		return errors.New("请使用事务[odshja]")
	}
	if user.Id == 0 {
		return errors.New("用户ID不能为空[odssihja]")
	}

	// App.LockById[db.Users](user.Id, tx)

	return App.UpdateById[db.Users](user.Id, map[string]any{
		"username":   user.Username,
		"updated_at": time.Now().Unix(),
	}, tx)
}

func (u *UsersDB) InsertUsers(username string, tx *sqlx.Tx) error {
	if tx == nil {
		return errors.New("请使用事务 [llm_insert]")
	}

	return App.Insert[db.Users](map[string]any{
		"username":   username,
		"created_at": time.Now().Unix(),
		"updated_at": time.Now().Unix(),
	}, tx)
}
