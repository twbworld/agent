package db

type Users struct {
	BaseField
	Username  string `db:"username" json:"username"`
	DeletedAt int64  `db:"deleted_at" json:"deleted_at"`
}

func (Users) TableName() string {
	return `users`
}
