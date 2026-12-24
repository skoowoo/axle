package skills

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

func TestPathSourceReadsSkillAndRejectsEscape(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "briefing")
	if err := os.MkdirAll(filepath.Join(skillDir, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("Use 3 bullets."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "references", "labels.txt"), []byte("a,b"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := NewPathSource(runtime.SkillMeta{Name: "briefing", Description: "Daily brief", Path: skillPath})
	list, err := src.List(context.Background())
	if err != nil || len(list) != 1 || list[0].Name != "briefing" {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	got, err := src.ReadSkill(context.Background(), "briefing", "")
	if err != nil || got != "Use 3 bullets." {
		t.Fatalf("ReadSkill SKILL.md = %q err=%v", got, err)
	}
	got, err = src.ReadSkill(context.Background(), "briefing", "references/labels.txt")
	if err != nil || got != "a,b" {
		t.Fatalf("ReadSkill resource = %q err=%v", got, err)
	}
	if _, err := src.ReadSkill(context.Background(), "briefing", "../../etc/passwd"); err == nil {
		t.Fatal("expected path escape to fail")
	}
}
