package web

import (
	"path/filepath"
	"testing"
)

func TestInApplication(t *testing.T) {
	appDir := t.TempDir()
	frameworkPkgDir := filepath.Join(frameworkDir, "web")

	tests := []struct {
		name string
		base string
		file string
		want bool
	}{
		{
			name: "framework source with forward slashes",
			base: frameworkPkgDir,
			file: filepath.ToSlash(filepath.Join(frameworkDir, "web", "view.go")),
			want: false,
		},
		{
			name: "framework test file inside base",
			base: frameworkPkgDir,
			file: filepath.ToSlash(filepath.Join(frameworkDir, "web", "web_test.go")),
			want: true,
		},
		{
			name: "vendor file inside application base",
			base: appDir,
			file: filepath.ToSlash(filepath.Join(appDir, "vendor", "example.com", "pkg", "dep.go")),
			want: false,
		},
		{
			name: "application handler inside base",
			base: appDir,
			file: filepath.ToSlash(filepath.Join(appDir, "routes", "web.go")),
			want: true,
		},
		{
			name: "external file outside application base",
			base: appDir,
			file: filepath.ToSlash(filepath.Join(t.TempDir(), "other.go")),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := inApplication(tt.base, tt.file); got != tt.want {
				t.Errorf("inApplication(%q, %q) = %t, want %t", tt.base, tt.file, got, tt.want)
			}
		})
	}
}
