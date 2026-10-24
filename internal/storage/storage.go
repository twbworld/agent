package storage

import "mime/multipart"

// Service 定义对象存储服务的通用接口
type Service interface {
	// UploadFile 上传 multipart 表单中的文件，并返回对象键。
	UploadFile(file *multipart.FileHeader) (string, error)
	// GetURL 为给定的对象键生成可公开访问的 URL。
	GetURL(objectKey string) string
	// Close 关闭底层客户端连接。
	Close() error
}
