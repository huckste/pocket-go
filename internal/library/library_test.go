package library

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestEntriesKeepSameNameOnDifferentDates(t *testing.T) {
	root := t.TempDir()
	audio := ID{Date: "2026-12-11", Name: "clip"}
	transcript := ID{Date: "2026-12-12", Name: "clip"}
	for id, ext := range map[ID]string{audio: ".mp3", transcript: ".txt"} {
		dir := filepath.Join(root, id.Date)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id.Name+ext), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	got, err := New(root, "").Entries()
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{{ID: audio, Audio: true}, {ID: transcript, Transcript: true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Entries() = %+v, want %+v", got, want)
	}
}
