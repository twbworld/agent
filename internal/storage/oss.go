package storage

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/utils"
)

type ossClient struct {
	client   *oss.Client
	config   config.Storage
	location *time.Location
}

// NewOSSClient 创建一个新的 Storage 服务客户端。
// location 用于注入时区信息。
func NewOSSClient(cfg config.Storage, location *time.Location) (Service, error) {
	// 增加未使用时的开关检测
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKeyId == "" || cfg.AccessKeySecret == "" {
		return &ossClient{config: cfg, location: location}, nil
	}

	// oss SDK 的 Endpoint 不包含协议头，如果配置中包含了协议头，需要去除
	endpoint := cfg.Endpoint
	if after, ok := strings.CutPrefix(endpoint, "http://"); ok {
		endpoint = after
	} else if after, ok := strings.CutPrefix(endpoint, "https://"); ok {
		endpoint = after
	}

	client, err := oss.New(endpoint, cfg.AccessKeyId, cfg.AccessKeySecret)
	if err != nil {
		return nil, fmt.Errorf("创建阿里云Storage客户端失败: %w", err)
	}

	return &ossClient{
		client:   client,
		config:   cfg,
		location: location,
	}, nil
}

func (s *ossClient) UploadFile(file *multipart.FileHeader) (string, error) {
	if s.client == nil {
		return "", fmt.Errorf("Storage服务未启用")
	}

	// 注意：BucketName 已经更改为 Bucket
	bucket, err := s.client.Bucket(s.config.Bucket)
	if err != nil {
		return "", fmt.Errorf("获取Storage Bucket失败: %w", err)
	}

	// 打开文件
	src, err := file.Open()
	if err != nil {
		return "", fmt.Errorf("打开上传文件失败: %w", err)
	}
	defer src.Close()

	// 读取文件内容用于哈希
	fileBytes, err := io.ReadAll(src)
	if err != nil {
		return "", fmt.Errorf("读取文件内容失败: %w", err)
	}

	// 生成对象键
	fileHash := utils.HashBytes(fileBytes)
	fileExt := filepath.Ext(file.Filename)
	fileName := fmt.Sprintf("%s%s", fileHash, fileExt)
	// 使用注入的时区信息
	objectKey := fmt.Sprintf("%s%s/%s", s.config.StoragePath, time.Now().In(s.location).Format("images/20060102"), fileName)

	// 上传文件内容
	err = bucket.PutObject(objectKey, bytes.NewReader(fileBytes)) // 修正：使用 bytes.NewReader
	if err != nil {
		return "", fmt.Errorf("上传文件到Storage失败: %w", err)
	}

	return objectKey, nil
}

func (s *ossClient) GetURL(objectKey string) string {
	if s.client == nil {
		return ""
	}

	if s.config.CdnDomain != "" {
		// 如果 CdnDomain 已经包含协议，直接使用。
		cdnURL, err := url.Parse(s.config.CdnDomain)
		if err == nil {
			// 确保路径拼接正确，避免双斜杠或丢失斜杠
			cdnURL.Path = strings.TrimSuffix(cdnURL.Path, "/") + "/" + strings.TrimPrefix(objectKey, "/")
			return cdnURL.String()
		}
		// 如果解析失败，回退到简单拼接
		return fmt.Sprintf("%s/%s", strings.TrimSuffix(s.config.CdnDomain, "/"), strings.TrimPrefix(objectKey, "/"))
	}
	// 回退到原始Storage URL
	// 假设 s.config.Endpoint 是不带协议的域名
	return fmt.Sprintf("https://%s.%s/%s", s.config.Bucket, s.config.Endpoint, objectKey)
}

func (s *ossClient) Close() error {
	// aliyun-oss-go-sdk v2/v3 客户端不需要显式关闭连接。
	return nil
}
