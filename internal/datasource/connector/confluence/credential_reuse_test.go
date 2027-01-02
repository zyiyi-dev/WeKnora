package confluence

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestCanReuseCredentials(t *testing.T) {
	tests := []struct {
		name   string
		stored *types.DataSourceConfig
		edited *types.DataSourceConfig
		want   bool
	}{
		{
			name: "settings base_url same origin",
			stored: &types.DataSourceConfig{
				Settings: map[string]any{"base_url": "https://wiki.corp.example"},
			},
			edited: &types.DataSourceConfig{
				Settings: map[string]any{"base_url": "https://wiki.corp.example/wiki"},
			},
			want: true,
		},
		{
			name: "settings base_url redirected to attacker host",
			stored: &types.DataSourceConfig{
				Settings:    map[string]any{"base_url": "https://wiki.corp.example"},
				Credentials: map[string]any{"api_token": "secret-pat"},
			},
			edited: &types.DataSourceConfig{
				Settings: map[string]any{"base_url": "https://attacker.example"},
			},
			want: false,
		},
		{
			name: "credentials base_url preserved when settings omits base_url",
			stored: &types.DataSourceConfig{
				Credentials: map[string]any{"base_url": "https://wiki.corp.example", "api_token": "secret-pat"},
			},
			edited: &types.DataSourceConfig{
				Settings: map[string]any{"space_keys": []string{"ENG"}},
			},
			want: true,
		},
		{
			name: "credentials base_url rejected when settings introduces different host",
			stored: &types.DataSourceConfig{
				Credentials: map[string]any{"base_url": "https://wiki.corp.example", "api_token": "secret-pat"},
			},
			edited: &types.DataSourceConfig{
				Settings: map[string]any{"base_url": "https://attacker.example"},
			},
			want: false,
		},
		{
			name: "settings base_url cleared fails closed",
			stored: &types.DataSourceConfig{
				Settings:    map[string]any{"base_url": "https://wiki.corp.example"},
				Credentials: map[string]any{"api_token": "secret-pat"},
			},
			edited: &types.DataSourceConfig{
				Settings: map[string]any{},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, CanReuseCredentials(tc.stored, tc.edited))
		})
	}
}
