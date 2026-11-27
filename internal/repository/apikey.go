package repository

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"

	"gorm.io/gorm"
)

// APIKey 是访问密钥。
type APIKey struct {
	ID               int64  `json:"id" gorm:"primaryKey"`
	Key              string `json:"key" gorm:"uniqueIndex;not null;column:key"`
	Name             string `json:"name" gorm:"not null;default:''"`
	Enabled          bool   `json:"enabled" gorm:"not null;default:true"`
	CreatedAt        string `json:"created_at" gorm:"not null;default:''"`
	GatewayNamespace string `json:"gateway_namespace"`
	TrustedIdentity  bool   `json:"trusted_identity" gorm:"not null;default:false"`
}

// GenerateAPIKey 生成随机密钥。
func GenerateAPIKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sk-" + hex.EncodeToString(b), nil
}

// ListAPIKeys 返回全部密钥。
func ListAPIKeys() []APIKey {
	var out []APIKey
	if err := db.Order("id ASC").Find(&out).Error; err != nil {
		return []APIKey{}
	}
	return out
}

// CreateAPIKey 新建密钥。
func CreateAPIKey(name, value string) (APIKey, error) {
	if value == "" {
		var err error
		if value, err = GenerateAPIKey(); err != nil {
			return APIKey{}, err
		}
	}
	k := APIKey{Key: value, Name: name, Enabled: true, CreatedAt: nowUTC()}
	if err := db.Create(&k).Error; err != nil {
		return APIKey{}, err
	}
	return k, nil
}

// DeleteAPIKey 删除密钥。
func DeleteAPIKey(id int64) int {
	res := db.Delete(&APIKey{}, id)
	if res.Error != nil {
		return 0
	}
	return int(res.RowsAffected)
}

// ValidateAPIKey 校验密钥。
func ValidateAPIKey(value string) bool {
	if value == "" || db == nil {
		return false
	}
	var cnt int64
	if err := db.Model(&APIKey{}).Where("key = ? AND enabled = ?", value, true).Count(&cnt).Error; err != nil {
		return false
	}
	return cnt > 0
}

// APIKeyByValue 返回有效接入密钥的配置，调用者不得将 Key 字段写入日志。
func APIKeyByValue(value string) *APIKey {
	if value == "" || db == nil {
		return nil
	}
	var key APIKey
	if db.Where("key = ? AND enabled = ?", value, true).First(&key).Error != nil {
		return nil
	}
	return &key
}

// UpdateAPIKeyGateway 配置该接入密钥的可信网关范围，轮换密钥可复用相同命名空间。
func UpdateAPIKeyGateway(id int64, namespace string, trusted bool) error {
	namespace = strings.TrimSpace(namespace)
	if trusted && namespace == "" {
		return errors.New("启用可信身份前，请填写网关命名空间")
	}
	result := db.Model(&APIKey{}).Where("id = ?", id).Updates(map[string]any{
		"gateway_namespace": namespace,
		"trusted_identity":  trusted,
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}
