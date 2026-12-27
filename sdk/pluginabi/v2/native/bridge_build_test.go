package native

import (
	"go/build"
	"slices"
	"testing"
)

func TestNativeBridgeBuildConstraints(t *testing.T) {
	tests := []struct {
		name         string
		goos         string
		goarch       string
		cgoEnabled   bool
		wantGoFiles  []string
		wantCgoFiles []string
		wantCFiles   []string
		forbidFiles  []string
	}{
		{
			name:        "windows-arm64-cgo-enabled-uses-pure-go-bridge",
			goos:        "windows",
			goarch:      "arm64",
			cgoEnabled:  true,
			wantGoFiles: []string{"bridge_windows.go", "channel.go"},
			forbidFiles: []string{"bridge_cgo.go", "bridge.c"},
		},
		{
			name:        "windows-arm64-cgo-disabled-uses-pure-go-bridge",
			goos:        "windows",
			goarch:      "arm64",
			cgoEnabled:  false,
			wantGoFiles: []string{"bridge_windows.go", "channel.go"},
			forbidFiles: []string{"bridge_cgo.go", "bridge.c"},
		},
		{
			name:        "windows-amd64-cgo-enabled-uses-pure-go-bridge",
			goos:        "windows",
			goarch:      "amd64",
			cgoEnabled:  true,
			wantGoFiles: []string{"bridge_windows.go", "channel.go"},
			forbidFiles: []string{"bridge_cgo.go", "bridge.c"},
		},
		{
			name:        "windows-amd64-cgo-disabled-uses-pure-go-bridge",
			goos:        "windows",
			goarch:      "amd64",
			cgoEnabled:  false,
			wantGoFiles: []string{"bridge_windows.go", "channel.go"},
			forbidFiles: []string{"bridge_cgo.go", "bridge.c"},
		},
		{
			name:        "windows-386-cgo-enabled-uses-pure-go-bridge",
			goos:        "windows",
			goarch:      "386",
			cgoEnabled:  true,
			wantGoFiles: []string{"bridge_windows.go", "channel.go"},
			forbidFiles: []string{"bridge_cgo.go", "bridge.c"},
		},
		{
			name:        "windows-386-cgo-disabled-uses-pure-go-bridge",
			goos:        "windows",
			goarch:      "386",
			cgoEnabled:  false,
			wantGoFiles: []string{"bridge_windows.go", "channel.go"},
			forbidFiles: []string{"bridge_cgo.go", "bridge.c"},
		},
		{
			name:         "linux-amd64-cgo-enabled-uses-cgo-bridge",
			goos:         "linux",
			goarch:       "amd64",
			cgoEnabled:   true,
			wantGoFiles:  []string{"channel.go"},
			wantCgoFiles: []string{"bridge_cgo.go"},
			wantCFiles:   []string{"bridge.c"},
			forbidFiles:  []string{"bridge_windows.go"},
		},
		{
			name:         "darwin-arm64-cgo-enabled-uses-cgo-bridge",
			goos:         "darwin",
			goarch:       "arm64",
			cgoEnabled:   true,
			wantGoFiles:  []string{"channel.go"},
			wantCgoFiles: []string{"bridge_cgo.go"},
			wantCFiles:   []string{"bridge.c"},
			forbidFiles:  []string{"bridge_windows.go"},
		},
		{
			name:        "darwin-arm64-cgo-disabled-excludes-native-bridges",
			goos:        "darwin",
			goarch:      "arm64",
			cgoEnabled:  false,
			forbidFiles: []string{"bridge_windows.go", "bridge_cgo.go", "bridge.c", "channel.go"},
		},
		{
			name:         "freebsd-amd64-cgo-enabled-uses-cgo-bridge",
			goos:         "freebsd",
			goarch:       "amd64",
			cgoEnabled:   true,
			wantGoFiles:  []string{"channel.go"},
			wantCgoFiles: []string{"bridge_cgo.go"},
			wantCFiles:   []string{"bridge.c"},
			forbidFiles:  []string{"bridge_windows.go"},
		},
		{
			name:        "linux-arm64-cgo-disabled-excludes-native-bridges",
			goos:        "linux",
			goarch:      "arm64",
			cgoEnabled:  false,
			forbidFiles: []string{"bridge_windows.go", "bridge_cgo.go", "bridge.c", "channel.go"},
		},
		{
			name:        "freebsd-arm64-cgo-disabled-excludes-native-bridges",
			goos:        "freebsd",
			goarch:      "arm64",
			cgoEnabled:  false,
			forbidFiles: []string{"bridge_windows.go", "bridge_cgo.go", "bridge.c", "channel.go"},
		},
		{
			name:         "solaris-amd64-cgo-enabled-uses-cgo-bridge",
			goos:         "solaris",
			goarch:       "amd64",
			cgoEnabled:   true,
			wantGoFiles:  []string{"channel.go"},
			wantCgoFiles: []string{"bridge_cgo.go"},
			wantCFiles:   []string{"bridge.c"},
			forbidFiles:  []string{"bridge_windows.go"},
		},
		{
			name:        "solaris-amd64-cgo-disabled-excludes-native-bridges",
			goos:        "solaris",
			goarch:      "amd64",
			cgoEnabled:  false,
			forbidFiles: []string{"bridge_windows.go", "bridge_cgo.go", "bridge.c", "channel.go"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := build.Default
			ctx.GOOS = tc.goos
			ctx.GOARCH = tc.goarch
			ctx.CgoEnabled = tc.cgoEnabled
			ctx.BuildTags = nil

			pkg, errImport := ctx.ImportDir(".", 0)
			if errImport != nil {
				t.Fatalf("ImportDir() error = %v", errImport)
			}

			for _, want := range tc.wantGoFiles {
				if !slices.Contains(pkg.GoFiles, want) {
					t.Errorf("GoFiles = %v, want %q", pkg.GoFiles, want)
				}
			}
			if len(tc.wantCgoFiles) == 0 && len(pkg.CgoFiles) != 0 {
				t.Errorf("CgoFiles = %v, want empty", pkg.CgoFiles)
			}
			for _, want := range tc.wantCgoFiles {
				if !slices.Contains(pkg.CgoFiles, want) {
					t.Errorf("CgoFiles = %v, want %q", pkg.CgoFiles, want)
				}
			}
			if len(tc.wantCFiles) == 0 && len(pkg.CFiles) != 0 {
				t.Errorf("CFiles = %v, want empty", pkg.CFiles)
			}
			for _, want := range tc.wantCFiles {
				if !slices.Contains(pkg.CFiles, want) {
					t.Errorf("CFiles = %v, want %q", pkg.CFiles, want)
				}
			}
			allSelected := make([]string, 0, len(pkg.GoFiles)+len(pkg.CgoFiles)+len(pkg.CFiles))
			allSelected = append(allSelected, pkg.GoFiles...)
			allSelected = append(allSelected, pkg.CgoFiles...)
			allSelected = append(allSelected, pkg.CFiles...)
			for _, forbid := range tc.forbidFiles {
				if slices.Contains(allSelected, forbid) {
					t.Errorf("selected files %v unexpectedly contain %q", allSelected, forbid)
				}
			}
		})
	}
}
