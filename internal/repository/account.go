package repository

import (
	"sync"
	"time"

	"gorm.io/gorm/clause"
)

// Account 是一条账号记录。
type Account struct {
	ID               uint              `json:"-" gorm:"primaryKey"`
	Email            string            `json:"email" gorm:"uniqueIndex;not null"`
	OrgUUID          string            `json:"org_uuid" gorm:"column:org_uuid"`
	EgressProxyID    uint              `json:"-" gorm:"not null;default:0;index"`
	Cookies          map[string]string `json:"-" gorm:"serializer:json"`
	Status           string            `json:"status,omitempty"`
	Disabled         bool              `json:"disabled" gorm:"not null;default:false"`
	CooldownUntil    *time.Time        `json:"cooldown_until,omitempty"`
	LastError        string            `json:"last_error,omitempty"`
	Failures         int               `json:"failures" gorm:"not null;default:0"`
	SubscriptionPlan string            `json:"subscription_plan"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
	Usage            *AccountUsage     `json:"usage" gorm:"serializer:json;type:text"`
	UsageUpdatedAt   *time.Time        `json:"usage_updated_at"`
	Models           []AccountModel    `json:"models" gorm:"serializer:json;type:text"`
	ModelsUpdatedAt  *time.Time        `json:"models_updated_at"`
}

type AccountModel struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Thinking      bool   `json:"thinking"`
	ContextWindow int    `json:"context_window"`
}

// AccountUsage 保存最近一次对话返回的额度窗口。
type AccountUsage struct {
	Windows map[string]UsageWindow `json:"windows"`
}

type UsageWindow struct {
	Status      string  `json:"status"`
	ResetsAt    int64   `json:"resets_at"`
	Utilization float64 `json:"utilization"`
}

// LoadAccounts 读取全部账号。
func LoadAccounts() []Account {
	var out []Account
	if err := db.Order("id ASC").Find(&out).Error; err != nil {
		return []Account{}
	}
	return out
}

// AccountByEmail 按邮箱取账号。
func AccountByEmail(email string) *Account {
	if email == "" {
		return nil
	}
	var a Account
	if db.Where("email = ?", email).First(&a).Error != nil {
		return nil
	}
	return &a
}

// AccountByID 使用稳定的数据库主键读取账号，供持久会话绑定使用。
func AccountByID(id uint) *Account {
	if id == 0 || db == nil {
		return nil
	}
	var account Account
	if db.First(&account, id).Error != nil {
		return nil
	}
	return &account
}

// UpsertAccount 写入或更新账号。
func UpsertAccount(a *Account) error {
	accountMu.Lock()
	defer accountMu.Unlock()
	// 重导入只替换登录和组织资料，不能覆盖并发生成写入的限流状态。
	if current := AccountByEmail(a.Email); current != nil && current.Status == "rate_limited" {
		a.Status = current.Status
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "email"}},
		DoUpdates: clause.AssignmentColumns([]string{"org_uuid", "cookies", "status", "subscription_plan", "updated_at", "models", "models_updated_at"}),
	}).Create(a).Error
}

// accountMu 串行化「读-改-写」的账号更新，避免刷新、巡检和额度回写互相覆盖。
var accountMu sync.Mutex

// ReleaseAccountCooldowns 原子释放到期限流，不覆盖暂停、失效或新延长的冷却。
func ReleaseAccountCooldowns(now time.Time) error {
	accountMu.Lock()
	defer accountMu.Unlock()
	return db.Model(&Account{}).Where("status = ? AND disabled = ? AND cooldown_until IS NOT NULL AND cooldown_until <= ?", "rate_limited", false, now).
		Updates(map[string]any{"status": "active", "cooldown_until": nil, "last_error": "", "failures": 0}).Error
}

// UpdateAccount 修改指定账号。
func UpdateAccount(email string, mutate func(*Account)) bool {
	accountMu.Lock()
	defer accountMu.Unlock()
	a := AccountByEmail(email)
	if a == nil {
		return false
	}
	mutate(a)
	return db.Omit("Usage", "UsageUpdatedAt", "EgressProxyID").Save(a).Error == nil
}

// UpdateAccountUsage 只更新额度，避免与账号刷新互相覆盖。
func UpdateAccountUsage(email string, usage *AccountUsage, capturedAt time.Time) error {
	return db.Model(&Account{}).
		Where("email = ? AND (usage_updated_at IS NULL OR usage_updated_at < ?)", email, capturedAt).
		Select("Usage", "UsageUpdatedAt").
		UpdateColumns(&Account{Usage: usage, UsageUpdatedAt: &capturedAt}).Error
}

// DeleteAccount 删除账号。
func DeleteAccount(email string) int {
	accountMu.Lock()
	defer accountMu.Unlock()
	res := db.Where("email = ?", email).Delete(&Account{})
	if res.Error != nil {
		return 0
	}
	return int(res.RowsAffected)
}

// DeleteAccountsByStatus 按状态删除账号。
func DeleteAccountsByStatus(statuses []string) []string {
	accountMu.Lock()
	defer accountMu.Unlock()
	removed := make([]string, 0)
	for _, a := range LoadAccounts() {
		for _, s := range statuses {
			if a.Status == s {
				if db.Where("email = ?", a.Email).Delete(&Account{}).Error == nil {
					removed = append(removed, a.Email)
				}
				break
			}
		}
	}
	return removed
}
