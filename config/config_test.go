package config

import (
	"path/filepath"
	"testing"

	"github.com/skoowoo/axle/agsh"
)

func TestSaveAgshAllowRoundTrip(t *testing.T) {
	dir := t.TempDir()
	agshPath := filepath.Join(dir, "agsh.json")

	if err := SaveAgshAllow(agshPath, "bash:go test"); err != nil {
		t.Fatalf("SaveAgshAllow: %v", err)
	}
	if err := SaveAgshAllow(agshPath, "bash:go build"); err != nil {
		t.Fatalf("SaveAgshAllow 2: %v", err)
	}
	// Duplicate should be idempotent.
	if err := SaveAgshAllow(agshPath, "bash:go test"); err != nil {
		t.Fatalf("SaveAgshAllow dup: %v", err)
	}
	if err := SaveAgshAllow(agshPath, "edit"); err != nil {
		t.Fatalf("SaveAgshAllow edit: %v", err)
	}

	fc, err := agsh.LoadConfigFile(agshPath)
	if err != nil {
		t.Fatalf("LoadConfigFile: %v", err)
	}
	if fc.Mode != "safe" || fc.Path.Root != "." {
		t.Fatalf("unexpected defaults: mode=%q root=%q", fc.Mode, fc.Path.Root)
	}
	if len(fc.Command.Allow) != 2 || fc.Command.Allow[0] != "go build" || fc.Command.Allow[1] != "go test" {
		t.Fatalf("unexpected command.allow: %+v", fc.Command.Allow)
	}
	if len(fc.Path.AllowWrite) != 1 || fc.Path.AllowWrite[0] != "." {
		t.Fatalf("unexpected path.allow_write: %+v", fc.Path.AllowWrite)
	}
}
