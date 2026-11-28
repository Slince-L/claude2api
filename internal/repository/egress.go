package repository

import (
	"errors"

	"gorm.io/gorm"
)

type EgressProxy struct {
	ID           uint   `json:"id" gorm:"primaryKey"`
	Name         string `json:"name" gorm:"not null"`
	URL          string `json:"-" gorm:"not null"`
	AccountCount int    `json:"account_count" gorm:"->;-:migration"`
}

var ErrEgressInUse = errors.New("仍有账号使用这个出口，请先更换账号的出口")

func ListEgressProxies() ([]EgressProxy, error) {
	items := []EgressProxy{}
	err := db.Model(&EgressProxy{}).Select("egress_proxies.*, (SELECT COUNT(*) FROM accounts WHERE accounts.egress_proxy_id = egress_proxies.id) AS account_count").Order("id ASC").Find(&items).Error
	return items, err
}

func EgressProxyByID(id uint) (EgressProxy, error) {
	var proxy EgressProxy
	err := db.First(&proxy, id).Error
	return proxy, err
}

func SaveEgressProxy(proxy *EgressProxy) error {
	if proxy.ID == 0 {
		return db.Create(proxy).Error
	}
	fields := map[string]any{"name": proxy.Name}
	if proxy.URL != "" {
		fields["url"] = proxy.URL
	}
	return requireUpdatedRow(db.Model(proxy).Updates(fields))
}

func DeleteEgressProxy(id uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := lockRowForUpdate(tx).Select("id").First(&EgressProxy{}, id).Error; err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&Account{}).Where("egress_proxy_id = ?", id).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return ErrEgressInUse
		}
		return requireUpdatedRow(tx.Delete(&EgressProxy{}, id))
	})
}

func SetAccountEgress(accountID, proxyID uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if proxyID != 0 {
			if err := lockRowForUpdate(tx).Select("id").First(&EgressProxy{}, proxyID).Error; err != nil {
				return err
			}
		}
		return requireUpdatedRow(tx.Model(&Account{}).Where("id = ?", accountID).Update("egress_proxy_id", proxyID))
	})
}

func requireUpdatedRow(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}
