package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tawanorg/claude-sync/internal/config"
)

const scopeTestSkills = 40

func scopeTestConfigFiles() []string {
	files := []string{"settings.json", "CLAUDE.md"}
	for i := 0; i < scopeTestSkills; i++ {
		files = append(files, fmt.Sprintf("skills/s%02d/SKILL.md", i))
	}
	return files
}

// newFullScopeMachines returns machines that share one store and are fully in sync on scope
// "full". Sessions outnumber the configuration files, so the 25 % deletion guard does not
// catch the loss of all configuration.
func newFullScopeMachines(t *testing.T) []*testEnv {
	t.Helper()
	store := newMockStorage()
	machines := []*testEnv{newTestMachine(t, store), newTestMachine(t, store), newTestMachine(t, store)}
	first := machines[0]
	for i := 0; i < 5*scopeTestSkills; i++ {
		rel := fmt.Sprintf("projects/p/%04d.jsonl", i)
		writeFile(t, first.claudeDir, rel, contentOf(rel))
	}
	for _, rel := range scopeTestConfigFiles() {
		writeFile(t, first.claudeDir, rel, contentOf(rel))
	}
	mustPush(t, first)
	for _, m := range machines[1:] {
		m.syncer.encryptor = first.syncer.encryptor
		mustPull(t, m)
	}
	time.Sleep(10 * time.Millisecond)
	return machines
}

func mustPush(t *testing.T, env *testEnv) *SyncResult {
	t.Helper()
	r, err := env.syncer.Push(context.Background())
	if err != nil || len(r.Errors) > 0 {
		t.Fatalf("push: err %v, result %+v", err, r)
	}
	return r
}

func mustPull(t *testing.T, env *testEnv) *SyncResult {
	t.Helper()
	r, err := env.syncer.Pull(context.Background())
	if err != nil || len(r.Errors) > 0 {
		t.Fatalf("pull: err %v, result %+v", err, r)
	}
	return r
}

func assertConfigIntact(t *testing.T, step string, machines []*testEnv) {
	t.Helper()
	want := scopeTestConfigFiles()
	for i, m := range machines {
		for _, rel := range want {
			if _, err := os.Stat(filepath.Join(m.claudeDir, filepath.FromSlash(rel))); err != nil {
				t.Errorf("%s: machine %d lost %s", step, i, rel)
			}
		}
	}
	objs, err := machines[0].syncer.storage.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	stored := 0
	for _, o := range objs {
		if !strings.HasPrefix(o.Key, "projects/") && !strings.HasPrefix(o.Key, "_") {
			stored++
		}
	}
	if stored != len(want) {
		t.Errorf("%s: store holds %d configuration files, want %d", step, stored, len(want))
	}
}

func TestSwitchingOneMachineToSessionsKeepsConfigOnTheOthers(t *testing.T) {
	machines := newFullScopeMachines(t)
	switched, full := machines[0], machines[1]

	switched.syncer.cfg.Scope = config.ScopeSessions
	if r := mustPush(t, switched); len(r.Deleted) != 0 {
		t.Errorf("push after the switch deleted %d files from the store", len(r.Deleted))
	}
	if r := mustPull(t, full); len(r.Archived) != 0 {
		t.Errorf("pull on a full machine archived %d files", len(r.Archived))
	}
	assertConfigIntact(t, "after one switch", machines)
}

func TestSwitchingEveryMachineToSessionsKeepsConfigAndSyncsSessions(t *testing.T) {
	machines := newFullScopeMachines(t)
	for _, m := range machines {
		m.syncer.cfg.Scope = config.ScopeSessions
	}
	for round := 0; round < 2; round++ {
		for _, m := range machines {
			mustPull(t, m)
			mustPush(t, m)
		}
	}
	assertConfigIntact(t, "after all switched", machines)

	const added, removed = "projects/p/new.jsonl", "projects/p/0000.jsonl"
	writeFile(t, machines[0].claudeDir, added, "a new session")
	if err := os.Remove(filepath.Join(machines[0].claudeDir, filepath.FromSlash(removed))); err != nil {
		t.Fatal(err)
	}
	mustPush(t, machines[0])
	mustPull(t, machines[1])
	if got := readFile(t, machines[1].claudeDir, added); got != "a new session" {
		t.Errorf("new session on the other machine = %q", got)
	}
	if _, err := os.Stat(filepath.Join(machines[1].claudeDir, filepath.FromSlash(removed))); !os.IsNotExist(err) {
		t.Errorf("a session deleted on one machine is still on the other (stat error %v)", err)
	}
}

func TestSessionsScopePullLeavesLocalConfigAlone(t *testing.T) {
	machines := newFullScopeMachines(t)
	full, switched := machines[0], machines[1]
	const skill, newSkill = "skills/s00/SKILL.md", "skills/new/SKILL.md"

	switched.syncer.cfg.Scope = config.ScopeSessions
	writeFile(t, switched.claudeDir, skill, "newer text on the switched machine")
	writeFile(t, full.claudeDir, skill, "changed on the full machine")
	writeFile(t, full.claudeDir, newSkill, "added on the full machine")
	mustPush(t, full)

	if r := mustPull(t, switched); len(r.Downloaded) != 0 {
		t.Errorf("pull downloaded files outside the scope: %v", r.Downloaded)
	}
	if got := readFile(t, switched.claudeDir, skill); got != "newer text on the switched machine" {
		t.Errorf("local skill was overwritten with %q", got)
	}
	if _, err := os.Stat(filepath.Join(switched.claudeDir, filepath.FromSlash(newSkill))); !os.IsNotExist(err) {
		t.Errorf("a skill outside the scope was created (stat error %v)", err)
	}
}

// A sync_paths list that names "scripts" must not carry scripts once the scope is "sessions",
// neither on a machine that already has them nor on a new one.
func TestSessionsScopeCapsCustomSyncPaths(t *testing.T) {
	store := newMockStorage()
	full, fresh := newTestMachine(t, store), newTestMachine(t, store)
	fresh.syncer.encryptor = full.syncer.encryptor
	custom := append(append([]string{}, config.SyncPaths...), "scripts")
	full.syncer.cfg.SyncPaths, fresh.syncer.cfg.SyncPaths = custom, custom

	const session, script = "projects/p/a.jsonl", "scripts/a.ps1"
	writeFile(t, full.claudeDir, session, "a session")
	writeFile(t, full.claudeDir, script, "stored script")
	mustPush(t, full)

	fresh.syncer.cfg.Scope = config.ScopeSessions
	preview, err := fresh.syncer.PreviewPull(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.WouldDownload) != 1 || preview.WouldDownload[0].Path != session {
		t.Errorf("preview on a new machine would download %+v, want only %s", preview.WouldDownload, session)
	}
	if r := mustPull(t, fresh); len(r.Downloaded) != 1 || r.Downloaded[0] != session {
		t.Errorf("a new machine downloaded %v, want only %s", r.Downloaded, session)
	}

	full.syncer.cfg.Scope = config.ScopeSessions
	time.Sleep(10 * time.Millisecond)
	writeFile(t, full.claudeDir, script, "edited after the switch")
	if r := mustPush(t, full); len(r.Uploaded) != 0 || len(r.Deleted) != 0 {
		t.Errorf("push after the switch uploaded %v and deleted %v", r.Uploaded, r.Deleted)
	}
}

func TestUnderSyncPaths(t *testing.T) {
	paths := []string{"projects", "history.jsonl", "nested/dir/"}
	for rel, want := range map[string]bool{
		"projects/p/a.jsonl": true,
		"history.jsonl":      true,
		"nested/dir/x":       true,
		"projects-old/a":     false,
		"history.jsonl.bak":  false,
		"nested/other":       false,
		"skills/s/SKILL.md":  false,
	} {
		if got := underSyncPaths(rel, paths); got != want {
			t.Errorf("underSyncPaths(%q) = %v, want %v", rel, got, want)
		}
	}
}
