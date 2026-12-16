package paths

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPathExist(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	missing := filepath.Join(dir, "nope")

	tests := []struct {
		name  string
		path  string
		isDir bool
		want  bool
	}{
		{name: "dir as dir", path: dir, isDir: true, want: true},
		{name: "dir as file", path: dir, isDir: false, want: false},
		{name: "file as file", path: file, isDir: false, want: true},
		{name: "file as dir", path: file, isDir: true, want: false},
		{name: "missing", path: missing, isDir: false, want: false},
		{name: "missing dir", path: missing, isDir: true, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, PathExist(tt.path, tt.isDir))
		})
	}

	require.True(t, DirExist(dir))
	require.False(t, DirExist(file))
	require.True(t, FileExist(file))
	require.False(t, FileExist(dir))
}
