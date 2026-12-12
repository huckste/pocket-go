//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/huckstes/pocket-go/internal/library"
)

func TestOfflineAppCanTranscribeLocalAudio(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	whisper := filepath.Join(t.TempDir(), "whisperx")
	script := `#!/bin/sh
name=$(basename "$1" .mp3)
while [ "$#" -gt 1 ] && [ "$1" != "--output_dir" ]; do shift; done
[ "$1" = "--output_dir" ] || exit 2
printf '[SPEAKER_00] Test transcript\n' > "$2/$name.txt"
`
	if err := os.WriteFile(whisper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	lib := library.New(root, whisper)
	id := library.ID{Date: "2026-12-12", Name: "fixture"}
	path, err := lib.AudioPath(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("audio fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := app{lib: lib}
	snapshot, err := a.refresh(t.Context())
	if err == nil || snapshot.Online || len(snapshot.Clips) != 1 {
		t.Fatalf("offline refresh: %+v, %v", snapshot, err)
	}
	clip := snapshot.Clips[0]
	if !clip.Local || clip.Remote {
		t.Fatalf("local clip mislabeled: %+v", clip)
	}
	text, err := a.transcript(t.Context(), clip)
	if err != nil || !strings.Contains(text, "[SPEAKER_00]") {
		t.Fatalf("transcribe local audio: %v", err)
	}
}
