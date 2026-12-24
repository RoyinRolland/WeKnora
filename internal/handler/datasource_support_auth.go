package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
)

type supportSessionStatus struct {
	SessionID string `json:"session_id"`
	KBID      string `json:"kb_id"`
	Status    string `json:"status"`
}

func supportAuthRequest(ctx context.Context, method, path string, body any) (int, []byte, error) {
	socket := strings.TrimSpace(os.Getenv("SUPPORT_AUTH_SOCKET"))
	if socket == "" {
		return 0, nil, io.ErrClosedPipe
	}
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://support-auth"+path, payload)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	if token := strings.TrimSpace(os.Getenv("SUPPORT_AUTH_SERVICE_TOKEN")); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 45 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	return response.StatusCode, data, err
}

func (h *DataSourceHandler) SupportAuthCreate(c *gin.Context) {
	var input struct {
		KBID string `json:"kb_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "kb_id is required"})
		return
	}
	if _, status, message := h.getOwnedKnowledgeBase(c.Request.Context(), c.GetUint64(types.TenantIDContextKey.String()), input.KBID); status != http.StatusOK {
		c.JSON(status, gin.H{"error": message})
		return
	}
	status, data, err := supportAuthRequest(c.Request.Context(), http.MethodPost, "/v1/sessions", input)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Support 登录服务不可用"})
		return
	}
	c.Data(status, "application/json", data)
}

func (h *DataSourceHandler) supportAuthOwnedSession(c *gin.Context) (*supportSessionStatus, bool) {
	status, data, err := supportAuthRequest(c.Request.Context(), http.MethodGet, "/v1/sessions/"+c.Param("session_id"), nil)
	if err != nil || status != http.StatusOK {
		c.JSON(http.StatusNotFound, gin.H{"error": "Support 登录会话不存在"})
		return nil, false
	}
	var session supportSessionStatus
	if err := json.Unmarshal(data, &session); err != nil || session.SessionID != c.Param("session_id") {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Support 登录服务响应无效"})
		return nil, false
	}
	if _, status, _ := h.getOwnedKnowledgeBase(c.Request.Context(), c.GetUint64(types.TenantIDContextKey.String()), session.KBID); status != http.StatusOK {
		c.JSON(http.StatusNotFound, gin.H{"error": "Support 登录会话不存在"})
		return nil, false
	}
	return &session, true
}

func (h *DataSourceHandler) SupportAuthStatus(c *gin.Context) {
	session, ok := h.supportAuthOwnedSession(c)
	if ok {
		c.JSON(http.StatusOK, session)
	}
}

func (h *DataSourceHandler) SupportAuthQR(c *gin.Context) {
	if _, ok := h.supportAuthOwnedSession(c); !ok {
		return
	}
	status, data, err := supportAuthRequest(c.Request.Context(), http.MethodGet, "/v1/sessions/"+c.Param("session_id")+"/qr", nil)
	if err != nil || status != http.StatusOK {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Support 二维码不可用"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"image_base64": base64.StdEncoding.EncodeToString(data)})
}

func (h *DataSourceHandler) SupportAuthReauth(c *gin.Context) {
	if _, ok := h.supportAuthOwnedSession(c); !ok {
		return
	}
	status, data, err := supportAuthRequest(c.Request.Context(), http.MethodPost, "/v1/sessions/"+c.Param("session_id")+"/reauth", nil)
	if err != nil || status != http.StatusOK {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Support 重新登录失败"})
		return
	}
	c.Data(http.StatusOK, "application/json", data)
}
