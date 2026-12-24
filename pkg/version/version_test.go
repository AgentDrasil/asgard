package version

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDefault(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "dev", Version)
}

func TestFromBuildInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{
			name: "nil build info",
			info: nil,
			want: "dev",
		},
		{
			name: "empty settings",
			info: &debug.BuildInfo{},
			want: "dev",
		},
		{
			name: "full sha and UTC time",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"},
					{Key: "vcs.time", Value: "2026-01-02T15:23:30Z"},
				},
			},
			want: "2026-01-02-15-23-30:01234567",
		},
		{
			name: "non-UTC time converted to UTC",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "abcdef123456"},
					{Key: "vcs.time", Value: "2026-01-02T10:23:30-05:00"},
				},
			},
			want: "2026-01-02-15-23-30:abcdef12",
		},
		{
			name: "short sha preserved",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "abc12"},
					{Key: "vcs.time", Value: "2026-01-02T15:23:30Z"},
				},
			},
			want: "2026-01-02-15-23-30:abc12",
		},
		{
			name: "revision without time",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef"},
				},
			},
			want: "01234567",
		},
		{
			name: "revision with invalid time",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef"},
					{Key: "vcs.time", Value: "not-a-timestamp"},
				},
			},
			want: "01234567",
		},
		{
			name: "time without revision",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.time", Value: "2026-01-02T15:23:30Z"},
				},
			},
			want: "dev",
		},
		{
			name: "modified flag does not alter version",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef"},
					{Key: "vcs.time", Value: "2026-01-02T15:23:30Z"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "2026-01-02-15-23-30:01234567",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, fromBuildInfo(tt.info))
		})
	}
}
