// Package library is the on-disk layout for recordings: one directory per
// date under root, holding <name>.mp3 audio, <name>.txt transcript and
// <name>.summary.md summary. Transcribe shells out to the configured
// WhisperX executable (no shell) only when no usable transcript exists yet.
package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// ID identifies one recording: the date directory and the recording name.
type ID struct {
	Date, Name string
}

// Entry is one recording found on disk. The booleans report which of the
// three files (audio, transcript, summary) actually exist and are non-empty.
type Entry struct {
	ID                         ID
	Audio, Transcript, Summary bool
}

// Library reads and writes the recording library rooted at root.
type Library struct {
	root     string
	whisperX string
}

// New returns a Library storing recordings under root and transcribing with
// the whisperX executable.
func New(root, whisperX string) *Library {
	return &Library{root: root, whisperX: whisperX}
}

// AudioPath returns the path of the audio file for id. It validates id but
// does not touch the disk: the file may not exist yet.
func (l *Library) AudioPath(id ID) (string, error) {
	if err := validID(id); err != nil {
		return "", err
	}
	return filepath.Join(l.root, id.Date, id.Name+".mp3"), nil
}

// Entries lists every recording on disk, sorted by Date then Name. A missing
// root yields an empty list, not an error. Names failing validName, symlinks,
// empty files, and files that are not .mp3/.txt/.summary.md are skipped.
func (l *Library) Entries() ([]Entry, error) {
	dirs, err := os.ReadDir(l.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("library: read root %s: %w", l.root, err)
	}

	byName := make(map[string]*Entry)
	for _, d := range dirs {
		if !d.IsDir() || !validName(d.Name()) {
			continue
		}
		dateDir := filepath.Join(l.root, d.Name())
		files, err := os.ReadDir(dateDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // removed mid-scan
			}
			return nil, fmt.Errorf("library: read %s: %w", dateDir, err)
		}
		for _, f := range files {
			// IsRegular also skips symlinks and the whisperx temp dirs.
			if !f.Type().IsRegular() {
				continue
			}
			base := f.Name()
			name, ext := base, ""
			switch {
			case strings.HasSuffix(base, ".mp3"):
				name, ext = strings.TrimSuffix(base, ".mp3"), ".mp3"
			case strings.HasSuffix(base, ".txt"):
				name, ext = strings.TrimSuffix(base, ".txt"), ".txt"
			case strings.HasSuffix(base, ".summary.md"):
				name, ext = strings.TrimSuffix(base, ".summary.md"), ".summary.md"
			default:
				continue // not one of the three library file kinds
			}
			if !validName(name) {
				continue
			}
			info, err := f.Info()
			if err != nil {
				return nil, fmt.Errorf("library: stat %s: %w", filepath.Join(dateDir, base), err)
			}
			if info.Size() == 0 {
				continue // empty files carry no content
			}
			e, ok := byName[name]
			if !ok {
				e = &Entry{ID: ID{Date: d.Name(), Name: name}}
				byName[name] = e
			}
			switch ext {
			case ".mp3":
				e.Audio = true
			case ".txt":
				e.Transcript = true
			default: // ".summary.md"
				e.Summary = true
			}
		}
	}

	out := make([]Entry, 0, len(byName))
	for _, e := range byName {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID.Date != out[j].ID.Date {
			return out[i].ID.Date < out[j].ID.Date
		}
		return out[i].ID.Name < out[j].ID.Name
	})
	return out, nil
}

// ReadTranscript returns the transcript text for id. A missing transcript
// reports an error matching os.ErrNotExist via errors.Is.
func (l *Library) ReadTranscript(id ID) (string, error) {
	return l.read(id, ".txt")
}

// ReadSummary returns the summary text for id. A missing summary reports an
// error matching os.ErrNotExist via errors.Is.
func (l *Library) ReadSummary(id ID) (string, error) {
	return l.read(id, ".summary.md")
}

func (l *Library) read(id ID, ext string) (string, error) {
	if err := validID(id); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(l.root, id.Date, id.Name+ext))
	if err != nil {
		return "", fmt.Errorf("library: read %s: %w", filepath.Join(l.root, id.Date, id.Name+ext), err)
	}
	return string(data), nil
}

// SaveSummary writes the summary atomically: a temp file in the date
// directory, then a rename over <name>.summary.md. The date directory is
// created if needed.
func (l *Library) SaveSummary(id ID, text string) error {
	if err := validID(id); err != nil {
		return err
	}
	dir := filepath.Join(l.root, id.Date)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("library: create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "*.summary.md.tmp")
	if err != nil {
		return fmt.Errorf("library: create temp summary: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("library: write summary: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("library: sync summary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("library: close summary: %w", err)
	}
	final := filepath.Join(dir, id.Name+".summary.md")
	if err := os.Rename(tmpName, final); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("library: commit summary: %w", err)
	}
	return nil
}

// Transcribe returns the transcript for id. A non-empty transcript already on
// disk is returned as-is, without running anything. Otherwise it runs the
// configured WhisperX executable directly (no shell) on the audio, moves the
// generated <name>.txt into place atomically, and returns its text. WhisperX
// output never appears in errors beyond the last 400 bytes of its stderr.
func (l *Library) Transcribe(ctx context.Context, id ID) (string, error) {
	if err := validID(id); err != nil {
		return "", err
	}
	dir := filepath.Join(l.root, id.Date)
	transcript := filepath.Join(dir, id.Name+".txt")

	if data, err := os.ReadFile(transcript); err == nil && len(data) > 0 && utf8.Valid(data) {
		return string(data), nil // already transcribed; never shell out
	}
	if l.whisperX == "" {
		return "", errors.New("library: no whisperx executable configured")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("library: create %s: %w", dir, err)
	}
	tmp, err := os.MkdirTemp(dir, "whisperx-*")
	if err != nil {
		return "", fmt.Errorf("library: create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }() // every path, success or failure

	var stderr tailBuf // bounded: only the last 400 bytes can reach an error
	cmd := exec.CommandContext(ctx, l.whisperX,
		filepath.Join(dir, id.Name+".mp3"),
		"--model", "large-v3",
		"--language", "en",
		"--diarize",
		"--compute_type", "int8",
		"--device", "cpu",
		"--output_format", "txt",
		"--output_dir", tmp,
		"--verbose", "False",
	)
	cmd.Stderr = &stderr
	// stdout is discarded: WhisperX writes results to --output_dir.
	if err := cmd.Run(); err != nil {
		if tail := stderr.string(); tail != "" {
			return "", fmt.Errorf("library: whisperx: %v: %s", err, tail)
		}
		return "", fmt.Errorf("library: whisperx: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(tmp, id.Name+".txt"))
	if err != nil {
		return "", fmt.Errorf("library: whisperx produced no transcript: %v", err)
	}
	if len(data) == 0 || !utf8.Valid(data) {
		return "", errors.New("library: whisperx transcript is empty or not valid UTF-8")
	}
	if err := os.Rename(filepath.Join(tmp, id.Name+".txt"), transcript); err != nil {
		return "", fmt.Errorf("library: commit transcript: %w", err)
	}
	return string(data), nil
}

// validName matches the recorder ID rule in internal/pocket: one path
// component of ASCII letters, digits, '.', '_' or '-'.
func validName(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") == ""
}

func validID(id ID) error {
	if !validName(id.Date) || !validName(id.Name) {
		return fmt.Errorf("library: invalid ID: date=%q name=%q", id.Date, id.Name)
	}
	return nil
}

// stderrTailBytes is the only amount of WhisperX output that may appear in
// an error.
const stderrTailBytes = 400

// tailBuf keeps only the last stderrTailBytes bytes written to it, so a
// chatty or hostile process cannot put unbounded output into an error.
type tailBuf struct{ b []byte }

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > stderrTailBytes {
		copy(t.b, t.b[len(t.b)-stderrTailBytes:]) // copy handles the overlap
		t.b = t.b[:stderrTailBytes]
	}
	return len(p), nil
}

func (t *tailBuf) string() string { return string(t.b) }
