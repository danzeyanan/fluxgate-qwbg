package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathsPortableAndUserConfigFallback(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "work")
	exeDir := filepath.Join(root, "bin")
	userCfg := filepath.Join(root, "usercfg")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(exeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Neither cwd nor exeDir has data/wasm -> falls back to userConfigDir/fluxgate
	dataDir, wasmPath := ResolvePaths(cwd, exeDir, userCfg, "")
	wantData := filepath.Join(userCfg, "fluxgate")
	if dataDir != wantData {
		t.Fatalf("expected user config dir %q, got %q", wantData, dataDir)
	}
	if wasmPath != filepath.Join(wantData, WasmFileName) {
		t.Fatalf("unexpected default wasmPath %q", wasmPath)
	}

	// 2. Portable binary folder has data/qoder_auth_wasm_bg.wasm -> selected from any cwd
	exeData := filepath.Join(exeDir, "data")
	if err := os.MkdirAll(exeData, 0o755); err != nil {
		t.Fatal(err)
	}
	exeWasm := filepath.Join(exeData, WasmFileName)
	if err := os.WriteFile(exeWasm, []byte("wasm"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir, wasmPath = ResolvePaths(cwd, exeDir, userCfg, "")
	if dataDir != exeData || wasmPath != exeWasm {
		t.Fatalf("expected portable exeDir (%q, %q), got (%q, %q)", exeData, exeWasm, dataDir, wasmPath)
	}

	// 3. Explicit FG_DATA_DIR wins for dataDir while still locating exeWasm
	override := filepath.Join(root, "custom-data")
	dataDir, wasmPath = ResolvePaths(cwd, exeDir, userCfg, override)
	if dataDir != override {
		t.Fatalf("expected override %q, got %q", override, dataDir)
	}
	if wasmPath != exeWasm {
		t.Fatalf("expected fallback to exeWasm %q, got %q", exeWasm, wasmPath)
	}
}
