package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A state.json that exists but cannot be read yields no state to save back.
func TestStateFileLoadUnreadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	state, fresh, err := (&StateFile{Path: path}).Load()
	if state != nil || fresh || !errors.Is(err, ErrStateUnreadable) {
		t.Fatalf("state=%v fresh=%v err=%v", state, fresh, err)
	}
}

// A corrupt state.json is renamed aside before an empty state is rebuilt.
func TestStateFileLoadCorruptRenamesAside(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, fresh, err := (&StateFile{Path: path}).Load()
	if state == nil || !fresh || !errors.Is(err, ErrStateCorrupt) {
		t.Fatalf("state=%v fresh=%v err=%v", state, fresh, err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("corrupt file still in place: %v", statErr)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "state.json.corrupt-") {
		t.Fatalf("entries=%v err=%v", entries, readErr)
	}
	raw, readErr := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if readErr != nil || string(raw) != "{broken" {
		t.Fatalf("backup=%q err=%v", raw, readErr)
	}
	if !strings.Contains(err.Error(), entries[0].Name()) {
		t.Fatalf("error does not name the backup: %v", err)
	}
}

// When the corrupt file cannot be renamed aside it stays in place and no
// empty state is handed out to overwrite it.
func TestStateFileLoadCorruptRenameFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := renameFile
	renameFile = func(string, string) error { return errors.New("rename refused") }
	defer func() { renameFile = orig }()
	state, fresh, err := (&StateFile{Path: path}).Load()
	if state != nil || fresh || !errors.Is(err, ErrStateUnreadable) {
		t.Fatalf("state=%v fresh=%v err=%v", state, fresh, err)
	}
	raw, readErr := os.ReadFile(path)
	if readErr != nil || string(raw) != "{broken" {
		t.Fatalf("original=%q err=%v", raw, readErr)
	}
}

func TestStateFileLoadMissing(t *testing.T) {
	state, fresh, err := (&StateFile{Path: filepath.Join(t.TempDir(), "state.json")}).Load()
	if state == nil || !fresh || err != nil {
		t.Fatalf("state=%v fresh=%v err=%v", state, fresh, err)
	}
}

// Save goes through a random temporary name: a fixed state.json.tmp is left
// alone, no temporary file remains, and the state reads back.
func TestStateFileSaveRandomTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path+".tmp", []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &StateFile{Path: path}
	st := NewState()
	st.Language = "en"
	if err := f.Save(st); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path + ".tmp")
	if err != nil || string(raw) != "sentinel" {
		t.Fatalf("fixed tmp=%q err=%v", raw, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries=%v err=%v", entries, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("mode=%v err=%v", info.Mode().Perm(), err)
		}
	}
	got, fresh, err := f.Load()
	if err != nil || fresh || got.Language != "en" {
		t.Fatalf("got=%+v fresh=%v err=%v", got, fresh, err)
	}
}
