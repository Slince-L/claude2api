package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func AdminEgressProxies(c *gin.Context) {
	rows, err := repository.ListEgressProxies()
	if egressError(c, err) {
		return
	}
	result := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		address := ""
		hasAuth := false
		if endpoint, err := service.ParseEgressURL(row.URL); err == nil {
			address, hasAuth = endpoint.Scheme+"://"+endpoint.Host, endpoint.User != nil
		}
		result = append(result, gin.H{"id": row.ID, "name": row.Name, "address": address, "has_auth": hasAuth, "account_count": row.AccountCount})
	}
	c.JSON(http.StatusOK, gin.H{"proxies": result})
}

func AdminSaveEgressProxy(c *gin.Context) {
	var input struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if c.ShouldBindJSON(&input) != nil || len(strings.TrimSpace(input.Name)) == 0 || len(input.Name) > 100 || len(input.URL) > 2048 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请检查出口名称与代理地址"})
		return
	}
	proxy := repository.EgressProxy{Name: strings.TrimSpace(input.Name)}
	if c.Request.Method == http.MethodPut {
		id, ok := egressID(c)
		if !ok {
			return
		}
		proxy.ID = id
	}
	if proxy.ID == 0 || strings.TrimSpace(input.URL) != "" {
		endpoint, err := service.ParseEgressURL(input.URL)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		proxy.URL = endpoint.String()
	}
	if egressError(c, repository.SaveEgressProxy(&proxy)) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": proxy.ID})
}

func AdminDeleteEgressProxy(c *gin.Context) {
	id, ok := egressID(c)
	if !ok || egressError(c, repository.DeleteEgressProxy(id)) {
		return
	}
	c.Status(http.StatusNoContent)
}

func AdminCheckEgressProxy(c *gin.Context) {
	id, ok := egressID(c)
	if !ok {
		return
	}
	proxy, err := repository.EgressProxyByID(id)
	if egressError(c, err) {
		return
	}
	ip, err := service.CheckEgressIP(c.Request.Context(), proxy.URL)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ip": ip})
}

func AdminSetAccountEgress(c *gin.Context) {
	var input struct {
		AccountID     uint  `json:"account_id"`
		EgressProxyID *uint `json:"egress_proxy_id"`
	}
	if c.ShouldBindJSON(&input) != nil || input.AccountID == 0 || input.EgressProxyID == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择要配置的账号和出口"})
		return
	}
	if egressError(c, repository.SetAccountEgress(input.AccountID, *input.EgressProxyID)) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"egress_proxy_id": *input.EgressProxyID})
}

func egressID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, strconv.IntSize)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请检查出口编号"})
		return 0, false
	}
	return uint(id), true
}

func egressError(c *gin.Context, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, gorm.ErrRecordNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "账号或出口已不存在，请刷新列表"})
	case errors.Is(err, repository.ErrEgressInUse):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "出口配置暂未保存，请稍后重试"})
	}
	return true
}
