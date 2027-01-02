package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type stubTenantAPIKeySvc struct {
	interfaces.TenantAPIKeyService
	key   *types.TenantAPIKey
	token string
}

func (s *stubTenantAPIKeySvc) ListAPIKeys(context.Context, uint64) ([]*types.TenantAPIKey, error) {
	return []*types.TenantAPIKey{s.key}, nil
}

func (s *stubTenantAPIKeySvc) CreateAPIKey(
	context.Context, interfaces.TenantAPIKeyCreateRequest,
) (*interfaces.TenantAPIKeyCreateResult, error) {
	return &interfaces.TenantAPIKeyCreateResult{APIKey: s.key, Token: s.token}, nil
}

func (s *stubTenantAPIKeySvc) UpdateAPIKey(
	context.Context, interfaces.TenantAPIKeyUpdateRequest,
) (*types.TenantAPIKey, error) {
	return s.key, nil
}

// Workspace API key list and update endpoints must mask api_key instead of
// returning the issued plaintext token, while creation returns the plaintext
// token once in data.token.
func TestTenantAPIKeyListAndUpdateMaskCredential(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issued := "sk-dummy-test-credential-abcdef0123456789"
	tenantID := uint64(7)
	stored := &types.TenantAPIKey{
		ID:         11,
		TenantID:   &tenantID,
		ScopeType:  types.APIKeyScopeTenant,
		Name:       "ci-key",
		APIKey:     issued,
		FullAccess: true,
	}
	h := &TenantHandler{apiKeyService: &stubTenantAPIKeySvc{key: stored, token: issued}}

	t.Run("ListAPIKeys returns masked api_key", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "7"}}
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/tenants/7/api-keys", nil)
		h.ListAPIKeys(c)
		require.Equal(t, http.StatusOK, w.Code)
		require.NotContains(t, w.Body.String(), issued)
		require.Contains(t, w.Body.String(), maskManagedAPIKey(issued))
	})

	t.Run("UpdateAPIKey returns masked api_key", func(t *testing.T) {
		body := `{"name":"ci-key-renamed","full_access":true}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "7"}, {Key: "key_id", Value: "11"}}
		c.Request = httptest.NewRequest(http.MethodPut, "/api/v1/tenants/7/api-keys/11", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		h.UpdateAPIKey(c)
		require.Equal(t, http.StatusOK, w.Code)
		require.NotContains(t, w.Body.String(), issued)
		require.Contains(t, w.Body.String(), maskManagedAPIKey(issued))
	})

	t.Run("CreateAPIKey returns masked api_key and one-time plaintext token", func(t *testing.T) {
		body := `{"name":"ci-key","full_access":true}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "7"}}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/tenants/7/api-keys", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		h.CreateAPIKey(c)
		require.Equal(t, http.StatusCreated, w.Code)
		var resp struct {
			Success bool `json:"success"`
			Data    struct {
				APIKey string `json:"api_key"`
				Token  string `json:"token"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, maskManagedAPIKey(issued), resp.Data.APIKey)
		require.Equal(t, issued, resp.Data.Token)
	})
}
