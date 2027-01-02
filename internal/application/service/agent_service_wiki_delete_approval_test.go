package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type wikiDeleteApprovalKBStub struct {
	interfaces.KnowledgeBaseService
	kb *types.KnowledgeBase
}

func (s *wikiDeleteApprovalKBStub) GetKnowledgeBaseByID(context.Context, string) (*types.KnowledgeBase, error) {
	return s.kb, nil
}

func (s *wikiDeleteApprovalKBStub) GetKnowledgeBaseByIDOnly(context.Context, string) (*types.KnowledgeBase, error) {
	return s.kb, nil
}

func (s *wikiDeleteApprovalKBStub) GetKnowledgeBasesByIDsOnly(
	context.Context, []string,
) ([]*types.KnowledgeBase, error) {
	return []*types.KnowledgeBase{s.kb}, nil
}

// A custom agent running with auto_write (OperationsAgentID == "") must still
// wrap destructive tools like wiki_delete_page in ConfirmedTool so destructive
// operations request approval, while non-destructive wiki writes run directly.
func TestRegisterTools_CustomAgentAutoWriteWrapsDestructiveWikiDelete(t *testing.T) {
	kb := &types.KnowledgeBase{
		ID:       "wiki-kb",
		TenantID: 7,
		Type:     types.KnowledgeBaseTypeDocument,
		IndexingStrategy: types.IndexingStrategy{
			WikiEnabled: true,
		},
	}
	svc := &agentService{
		knowledgeBaseService: &wikiDeleteApprovalKBStub{kb: kb},
	}
	registry := tools.NewToolRegistry()
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(7))
	ctx = context.WithValue(ctx, types.TenantRoleContextKey, types.TenantRoleOwner)
	cfg := &types.AgentConfig{
		AllowedTools:    []string{tools.ToolWikiWritePage, tools.ToolWikiDeletePage},
		AssistantAccess: types.AssistantAccessAutoWrite,
		WritableKBIDs:   []string{kb.ID},
		SearchTargets: types.SearchTargets{
			{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: kb.ID, TenantID: 7},
		},
	}

	err := svc.registerTools(ctx, registry, cfg, nil, nil, "sess-1", nil)
	require.NoError(t, err)

	deleteTool, err := registry.GetTool(tools.ToolWikiDeletePage)
	require.NoError(t, err)
	_, isConfirmedDelete := deleteTool.(*tools.ConfirmedTool)
	require.True(t, isConfirmedDelete, "wiki_delete_page must require confirmation even under auto_write")

	writeTool, err := registry.GetTool(tools.ToolWikiWritePage)
	require.NoError(t, err)
	_, isConfirmedWrite := writeTool.(*tools.ConfirmedTool)
	require.False(t, isConfirmedWrite, "ordinary wiki writes stay automatic under auto_write")
}
