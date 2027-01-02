package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type suggestionMessageStub struct {
	interfaces.MessageService
	msg *types.Message
}

func (s *suggestionMessageStub) GetMessage(context.Context, string, string) (*types.Message, error) {
	return s.msg, nil
}

type suggestionAgentShareStub struct {
	interfaces.AgentShareService
	allowed bool
	err     error
}

func (s *suggestionAgentShareStub) GetSharedAgentForTenant(
	_ context.Context, _ uint64, _ types.TenantRole, agentID string, sourceTenantID ...uint64,
) (*types.CustomAgent, error) {
	if s.err != nil {
		return nil, s.err
	}
	if !s.allowed {
		return nil, errors.New("not shared")
	}
	var src uint64
	if len(sourceTenantID) > 0 {
		src = sourceTenantID[0]
	}
	return &types.CustomAgent{ID: agentID, TenantID: src}, nil
}

type suggestionModelStub struct {
	interfaces.ModelService
	calls int
}

func (s *suggestionModelStub) GetChatModel(context.Context, string) (chat.Chat, error) {
	s.calls++
	return nil, errors.New("should not be reached")
}

func TestEnsureFollowUps_DeniesRevokedSharedAgentBeforeModelCall(t *testing.T) {
	msg := &types.Message{
		ID:            "msg-1",
		SessionID:     "sess-1",
		Role:          "assistant",
		IsCompleted:   true,
		Content:       "Answer from shared agent",
		AgentID:       "shared-agent",
		AgentTenantID: 200,
		ModelID:       "victim-model",
		ExecutionContext: types.MessageExecutionContext{
			QuestionSuggestions: &types.QuestionSuggestionConfig{
				FollowUps: types.FollowUpSuggestionConfig{
					Enabled:         true,
					AllowRegenerate: true,
				},
			},
		},
	}

	callerCtx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(100))
	callerCtx = context.WithValue(callerCtx, types.TenantRoleContextKey, types.TenantRoleOwner)

	t.Run("revoked share fails closed before touching repo or model", func(t *testing.T) {
		models := &suggestionModelStub{}
		svc := NewMessageSuggestionService(
			nil, // repo must not even be touched when share is revoked
			&suggestionMessageStub{msg: msg},
			models,
			nil,
			&suggestionAgentShareStub{allowed: false},
		)
		_, err := svc.EnsureFollowUps(callerCtx, "sess-1", "msg-1", true)
		require.ErrorIs(t, err, access.ErrForbidden)
		require.Zero(t, models.calls)
	})

	t.Run("generateWithModel also enforces live share check", func(t *testing.T) {
		models := &suggestionModelStub{}
		svc := &messageSuggestionService{
			modelService:      models,
			agentShareService: &suggestionAgentShareStub{allowed: false},
		}
		_, _, err := svc.generateWithModel(
			callerCtx, msg, "Answer", suggestionGenerationContext{},
			types.FollowUpSuggestionConfig{Enabled: true, ModelID: "victim-model"}, 3,
		)
		require.ErrorIs(t, err, access.ErrForbidden)
		require.Zero(t, models.calls)
	})

	t.Run("active share passes authorization check", func(t *testing.T) {
		svc := &messageSuggestionService{
			agentShareService: &suggestionAgentShareStub{allowed: true},
		}
		require.NoError(t, svc.authorizeSharedAgentAccess(callerCtx, msg))
	})

	t.Run("same-tenant message needs no share lookup", func(t *testing.T) {
		ownMsg := *msg
		ownMsg.AgentTenantID = 100
		svc := &messageSuggestionService{}
		require.NoError(t, svc.authorizeSharedAgentAccess(callerCtx, &ownMsg))
	})
}
