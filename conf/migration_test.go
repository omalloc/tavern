package conf_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/omalloc/tavern/conf"
)

func TestPromotionCooldownConfig(t *testing.T) {
	for _, tc := range []struct {
		config string
		want   time.Duration
	}{
		{"{}", time.Minute},
		{"window: 3m", 3 * time.Minute},
		{"window: 3m\ncooldown: 20s", 20 * time.Second},
		{"window: 3m\ncooldown: 0s", 0},
	} {
		var p conf.Promote
		require.NoError(t, yaml.Unmarshal([]byte(tc.config), &p))
		require.Equal(t, tc.want, p.PromotionCooldown(), tc.config)
	}
}
