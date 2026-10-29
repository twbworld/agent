package dao

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/twbworld/agent/model/db"
)

var (
	// DAO 层内部维护的反射字段缓存
	columnCache    sync.Map
	safeColumnName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// getColumns 解析结构体的 db tag 字段, 避免 SELECT *
func (g *DBGroup) getColumns[T db.DBfunc]() string {
	typ := reflect.TypeFor[T]()
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	if val, ok := columnCache.Load(typ); ok {
		return val.(string)
	}

	var cols []string
	for field := range typ.Fields() {
		// 处理内嵌结构体（如 BaseField）
		if field.Anonymous && field.Type.Kind() == reflect.Struct {
			for subField := range field.Type.Fields() {
				if tag := subField.Tag.Get("db"); tag != "" && tag != "-" {
					cols = append(cols, "`"+tag+"`")
				}
			}
			continue
		}
		if tag := field.Tag.Get("db"); tag != "" && tag != "-" {
			cols = append(cols, "`"+tag+"`")
		}
	}

	colStr := strings.Join(cols, ", ")
	columnCache.Store(typ, colStr)
	return colStr
}

func (g *DBGroup) GetByCol[T db.DBfunc](dest *T, col string, val any, tx ...*sqlx.Tx) error {
	var t T
	query := fmt.Sprintf("SELECT %s FROM `%s` WHERE `%s`=? LIMIT 1", g.getColumns[T](), t.TableName(), col)
	if len(tx) > 0 && tx[0] != nil {
		return tx[0].Get(dest, query, val)
	} else if DB == nil {
		return errors.New("数据库服务未初始化")
	}
	return DB.Get(dest, query, val)
}

// SelectWhere 通用条件批量查询
func (g *DBGroup) SelectWhere[T db.DBfunc](dest *[]T, where string, args []any, tx ...*sqlx.Tx) error {
	var t T
	query := fmt.Sprintf("SELECT %s FROM `%s` WHERE %s", g.getColumns[T](), t.TableName(), where)
	if len(tx) > 0 && tx[0] != nil {
		return tx[0].Select(dest, query, args...)
	} else if DB == nil {
		return errors.New("数据库服务未初始化")
	}
	return DB.Select(dest, query, args...)
}

func (g *DBGroup) Insert[T db.DBfunc](data map[string]any, tx *sqlx.Tx) error {
	if len(data) < 1 {
		return nil
	}

	// 应用代码层统一注入创建与更新时间
	tags := db.GetBaseFieldDBTags()
	now := time.Now().Unix()
	if _, ok := data[tags.CreatedAtDBTag]; !ok && tags.CreatedAtDBTag != "" {
		data[tags.CreatedAtDBTag] = now
	}
	if _, ok := data[tags.UpdatedAtDBTag]; !ok && tags.UpdatedAtDBTag != "" {
		data[tags.UpdatedAtDBTag] = now
	}

	var (
		t      T
		fields strings.Builder
		values strings.Builder
		args   = make([]any, 0, len(data))
	)

	for k, v := range data {
		if !safeColumnName.MatchString(k) {
			return fmt.Errorf("非法列名: %q", k)
		}
		fields.WriteString("`")
		fields.WriteString(k)
		fields.WriteString("`,")
		values.WriteString("?,")
		args = append(args, v)
	}

	query := fmt.Sprintf("INSERT INTO `%s`(%s) VALUES(%s)",
		t.TableName(),
		strings.TrimRight(fields.String(), ","),
		strings.TrimRight(values.String(), ","),
	)

	_, err := tx.Exec(query, args...)
	return err
}

func (g *DBGroup) UpdateById[T db.DBfunc](id uint, data map[string]any, tx *sqlx.Tx) error {
	if len(data) < 1 {
		return nil
	}

	tags := db.GetBaseFieldDBTags()
	if _, ok := data[tags.UpdatedAtDBTag]; !ok && tags.UpdatedAtDBTag != "" {
		data[tags.UpdatedAtDBTag] = time.Now().Unix()
	}

	var (
		t      T
		fields strings.Builder
		args   = make([]any, 0, len(data)+1)
	)

	for k, v := range data {
		if !safeColumnName.MatchString(k) {
			return fmt.Errorf("非法列名: %q", k)
		}
		fmt.Fprintf(&fields, "`%s` = ?,", k)
		args = append(args, v)
	}

	args = append(args, id)

	query := fmt.Sprintf("UPDATE `%s` SET %s WHERE `id` = ?",
		t.TableName(),
		strings.TrimRight(fields.String(), ","),
	)

	_, err := tx.Exec(query, args...)
	return err
}

// DeleteById 泛型按主键删除
func (g *DBGroup) DeleteById[T db.DBfunc](id uint, tx *sqlx.Tx) error {
	var t T
	query := fmt.Sprintf("DELETE FROM `%s` WHERE `id`=?", t.TableName())
	_, err := tx.Exec(query, id)
	return err
}

// LockById 泛型行级悲观锁排他锁 (FOR UPDATE)
// 业务逻辑极度复杂下使用
// 大多业务下: 直接使用UpdateById即可,不需要加锁
// 当需要直接修改字段为某个字而不是增加或减少数量时: 利用"version"
func (g *DBGroup) LockById[T db.DBfunc](id uint, tx *sqlx.Tx) error {
	if !CanLock || DB == nil {
		return nil
	}
	var t T
	query := fmt.Sprintf("SELECT `id` FROM `%s` WHERE `id`=? FOR UPDATE", t.TableName())
	_, err := tx.Exec(query, id)
	return err
}
