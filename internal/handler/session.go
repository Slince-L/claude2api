package handler

import (
	"net/http"
	"strconv"
	"strings"

	"claude2api/internal/repository"
	"claude2api/internal/service"

	"github.com/gin-gonic/gin"
)

// sessionAdminView 只返回运维信息，避免会话正文和上游响应进入列表接口。
func sessionAdminView(session repository.ConversationSession, emails map[uint]string) gin.H {
	email := emails[session.AccountID]
	if email == "" {
		email = session.AccountEmail
	}
	return gin.H{
		"id": session.ID, "scope": session.Scope, "user_id": session.UserID,
		"last_api_key_id":   session.LastAPIKeyID,
		"client_session_id": session.ClientSessionID, "generation": session.Generation,
		"model": session.Model, "account_id": session.AccountID, "account_email": email,
		"conversation_uuid": session.ConversationUUID, "state": session.State,
		"last_used_at": session.LastUsedAt, "expires_at": session.ExpiresAt,
		"created_at": session.CreatedAt, "updated_at": session.UpdatedAt,
		"last_error": session.LastError, "migration_count": session.MigrationCount,
	}
}

func sessionAccountEmails() map[uint]string {
	emails := map[uint]string{}
	for _, account := range repository.LoadAccounts() {
		emails[account.ID] = account.Email
	}
	return emails
}

// AdminSessions 返回有上限的最近会话列表，不读取业务正文。
func AdminSessions(c *gin.Context) {
	limit := atoiDefault(c.Query("limit"), 100)
	if limit < 1 || limit > 200 {
		limit = 100
	}
	sessions, err := repository.ListSessions(limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "暂时无法读取会话，请稍后刷新"})
		return
	}
	emails := sessionAccountEmails()
	views := make([]gin.H, 0, len(sessions))
	for _, session := range sessions {
		views = append(views, sessionAdminView(session, emails))
	}
	c.JSON(http.StatusOK, gin.H{"sessions": views, "limit": limit})
}

func adminSessionID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请从会话列表选择一条会话"})
		return 0, false
	}
	return uint(id), true
}

// AdminSessionDetail 返回会话绑定与迁移事件，不返回消息历史。
func AdminSessionDetail(c *gin.Context) {
	id, ok := adminSessionID(c)
	if !ok {
		return
	}
	session, err := repository.SessionByID(id)
	if err != nil || session == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "这条会话已不存在，请刷新列表"})
		return
	}
	events, err := repository.ListSessionEvents(id, 50)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "暂时无法读取会话记录，请稍后重试"})
		return
	}
	checkpoints, err := repository.CountSessionCheckpoints(id, session.Generation)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "暂时无法读取续聊检查点，请稍后重试"})
		return
	}
	view := sessionAdminView(*session, sessionAccountEmails())
	view["checkpoint_count"] = checkpoints
	c.JSON(http.StatusOK, gin.H{"session": view, "events": events})
}

// AdminSessionReset 标记下一轮核对原网页会话，保留现有账号和 chat，不在后台另发模型请求。
func AdminSessionReset(c *gin.Context) {
	id, ok := adminSessionID(c)
	if !ok {
		return
	}
	session, err := repository.SessionByID(id)
	if err != nil || session == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "这条会话已不存在，请刷新列表"})
		return
	}
	if session.State == "closed" || session.State == "expired" {
		c.JSON(http.StatusConflict, gin.H{"error": "这条会话已结束或到期，请从客户端新建会话"})
		return
	}
	if session.State == "pending" {
		c.JSON(http.StatusConflict, gin.H{"error": "本轮正在处理，请等待结束后再核对"})
		return
	}
	if err := repository.MarkSessionReset(id, "管理员要求下轮核对原会话，保留当前账号和网页 chat"); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "暂时无法标记这条会话，请刷新后重试"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// AdminSessionClose 结束当前网页会话绑定，保留到期清理所需记录。
func AdminSessionClose(c *gin.Context) {
	id, ok := adminSessionID(c)
	if !ok {
		return
	}
	if err := repository.CloseSession(id, "管理员结束会话"); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "暂时无法结束这条会话，请刷新后重试"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// AdminAccountState 暂停或恢复账号分配，登录失效仍需重新导入或验证。
func AdminAccountState(c *gin.Context) {
	var body struct {
		Email    string `json:"email"`
		Disabled *bool  `json:"disabled"`
	}
	if c.ShouldBindJSON(&body) != nil || strings.TrimSpace(body.Email) == "" || body.Disabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择账号并指定暂停或恢复"})
		return
	}
	email := strings.TrimSpace(body.Email)
	if !repository.UpdateAccount(email, func(account *repository.Account) {
		account.Disabled = *body.Disabled
	}) {
		c.JSON(http.StatusNotFound, gin.H{"error": "账号已不存在，请刷新列表"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"account": service.PublicAccountView(repository.AccountByEmail(email))})
}

// AdminKeyGateway 限定哪些接入密钥可以声明可信用户身份，普通密钥默认不启用。
func AdminKeyGateway(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	var body struct {
		Namespace string `json:"gateway_namespace"`
		Trusted   *bool  `json:"trusted_identity"`
	}
	if err != nil || id < 1 || c.ShouldBindJSON(&body) != nil || body.Trusted == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择密钥并填写网关身份设置"})
		return
	}
	namespace := strings.TrimSpace(body.Namespace)
	if *body.Trusted && (namespace == "" || len(namespace) > 128) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "启用可信身份时，请填写 1 至 128 字节的网关标识"})
		return
	}
	if err := repository.UpdateAPIKeyGateway(id, namespace, *body.Trusted); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "暂时无法保存这把密钥的网关设置，请刷新后重试"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
