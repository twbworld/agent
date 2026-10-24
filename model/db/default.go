package db

import (
	"reflect"
	"sync"
	"time"

	"github.com/twbworld/agent/utils"
)

var Tz = time.Local

// 所有表都需实现的抽象接口
type DBfunc interface {
	TableName() string
}

// 可能为null的字段, 用指针
type BaseField struct {
	Id        uint  `db:"id" json:"id"`
	CreatedAt int64 `db:"created_at" json:"created_at"`
	UpdatedAt int64 `db:"updated_at" json:"-"`
}

func (b *BaseField) CreatedAtFormat() string {
	return utils.TimeFormat(b.CreatedAt, Tz)
}

func (b *BaseField) UpdateAtFormat() string {
	return utils.TimeFormat(b.UpdatedAt, Tz)
}

type dbTag struct {
	CreatedAtDBTag string
	UpdatedAtDBTag string
}

var GetBaseFieldDBTags = sync.OnceValue(func() dbTag {
	var info dbTag
	t := reflect.TypeFor[BaseField]()

	if field, found := t.FieldByName("CreatedAt"); found {
		info.CreatedAtDBTag = field.Tag.Get("db")
	}
	if field, found := t.FieldByName("UpdatedAt"); found {
		info.UpdatedAtDBTag = field.Tag.Get("db")
	}
	return info
})
