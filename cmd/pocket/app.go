//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/huckstes/pocket-go/internal/bluez"
	"github.com/huckstes/pocket-go/internal/library"
	"github.com/huckstes/pocket-go/internal/localai"
	"github.com/huckstes/pocket-go/internal/pocket"
	"github.com/huckstes/pocket-go/internal/search"
	"github.com/huckstes/pocket-go/internal/tui"
)

const embedModel = "nomic-embed-text:latest"
const searchLimit = 10

func runApp(ctx context.Context, args []string) error {
	mac := ""
	switch len(args) {
	case 0:
	case 1:
		m, err := bluez.NormalizeMAC(args[0])
		if err != nil {
			return err
		}
		mac = m
	default:
		return errors.New("usage: pocket app [recorder-mac]")
	}

	root, err := libraryRoot()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("create library root %s: %w", root, err)
	}

	ai, err := localai.New("", "", embedModel)
	if err != nil {
		return err
	}

	a := &app{
		mac:   mac,
		lib:   library.New(root, whisperXPath()),
		ai:    ai,
		ix:    search.New(filepath.Join(root, ".embeddings"), embedModel, ai.Embed),
		iface: wifiIface(),
	}

	return tui.Run(ctx, tui.Actions{
		LoadLocal:  a.loadLocal,
		Refresh:    a.refresh,
		Download:   a.download,
		Transcript: a.transcript,
		Summarize:  a.summarize,
		Search:     a.search,
		Record:     a.record,
		Delete:     a.delete,
	})
}

type app struct {
	mac   string
	lib   *library.Library
	ai    *localai.Client
	ix    *search.Index
	iface string
}

func (a *app) recorder() (string, error) {
	if a.mac != "" {
		return a.mac, nil
	}
	return pocket.ConfiguredAddress()
}

func (a *app) loadLocal(ctx context.Context) ([]tui.Clip, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := a.lib.Entries()
	if err != nil {
		return nil, err
	}
	clips := make([]tui.Clip, 0, len(entries))
	for _, e := range entries {
		clips = append(clips, tui.Clip{
			Date:       e.ID.Date,
			Name:       e.ID.Name,
			Local:      e.Audio,
			Transcript: e.Transcript,
			Summary:    e.Summary,
		})
	}
	sortClips(clips)
	return clips, nil
}

func (a *app) refresh(ctx context.Context) (tui.Snapshot, error) {
	local, err := a.loadLocal(ctx)
	result := tui.Snapshot{Battery: -1, Clips: local}
	if err != nil {
		return result, err
	}
	mac, err := a.recorder()
	if err != nil {
		return result, err
	}
	tui.ReportProgress(ctx, "connecting over Bluetooth and reading recordings")
	snap, err := pocket.Inspect(ctx, mac)
	if err != nil {
		return result, err
	}
	clips := make(map[library.ID]tui.Clip, len(local))
	for _, clip := range local {
		clips[library.ID{Date: clip.Date, Name: clip.Name}] = clip
	}
	for _, d := range snap.Dates {
		for _, f := range d.Files {
			id := library.ID{Date: d.Date, Name: f.Timestamp}
			clip := clips[id]
			clip.Date, clip.Name = id.Date, id.Name
			clip.Duration, clip.Remote = f.DurationS, true
			clips[id] = clip
		}
	}
	result.Clips = make([]tui.Clip, 0, len(clips))
	for _, clip := range clips {
		result.Clips = append(result.Clips, clip)
	}
	sortClips(result.Clips)
	result.Battery, result.Online = snap.Battery, true
	if snap.State >= 0 {
		result.State = pocket.StateName(snap.State)
	}
	return result, nil
}

func (a *app) download(ctx context.Context, clip tui.Clip, wifi bool) error {
	path, err := a.lib.AudioPath(library.ID{Date: clip.Date, Name: clip.Name})
	if err != nil {
		return err
	}
	ready, err := audioPresent(path)
	if err != nil || ready {
		return err
	}
	if !clip.Remote {
		return fmt.Errorf("%s/%s is not available on the recorder", clip.Date, clip.Name)
	}
	mac, err := a.recorder()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create library directory: %w", err)
	}
	if wifi {
		tui.ReportProgress(ctx, "downloading audio via recorder Wi-Fi")
		_, err = pocket.DownloadWiFi(ctx, mac, clip.Date, clip.Name, path, a.iface)
	} else {
		tui.ReportProgress(ctx, "downloading audio via Bluetooth")
		_, err = pocket.Download(ctx, mac, clip.Date, clip.Name, path)
	}
	return err
}

func (a *app) transcript(ctx context.Context, clip tui.Clip) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	id := library.ID{Date: clip.Date, Name: clip.Name}
	if text, err := a.lib.ReadTranscript(id); err == nil && strings.TrimSpace(text) != "" {
		return text, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := a.download(ctx, clip, false); err != nil {
		return "", err
	}
	tui.ReportProgress(ctx, "running WhisperX on CPU: speech and speaker labels")
	return a.lib.Transcribe(ctx, id)
}

func (a *app) summarize(ctx context.Context, clip tui.Clip) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	id := library.ID{Date: clip.Date, Name: clip.Name}
	if text, err := a.lib.ReadSummary(id); err == nil && strings.TrimSpace(text) != "" {
		return text, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	transcript, err := a.transcript(ctx, clip)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	tui.ReportProgress(ctx, "generating summary with local Ollama")
	summary, err := a.ai.Summarize(ctx, transcript)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := a.lib.SaveSummary(id, summary); err != nil {
		return "", err
	}
	return summary, nil
}

func (a *app) search(ctx context.Context, query string) ([]tui.SearchHit, error) {
	entries, err := a.lib.Entries()
	if err != nil {
		return nil, err
	}
	docID := func(id library.ID) string { return id.Date + "/" + id.Name }
	byID := make(map[string]tui.Clip, len(entries))
	var docs []search.Document
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !e.Transcript {
			continue
		}
		text, err := a.lib.ReadTranscript(e.ID)
		if err != nil {
			return nil, err
		}
		key := docID(e.ID)
		docs = append(docs, search.Document{ID: key, Text: text})
		byID[key] = tui.Clip{
			Date:       e.ID.Date,
			Name:       e.ID.Name,
			Local:      e.Audio,
			Transcript: true,
			Summary:    e.Summary,
		}
	}
	hits, err := a.ix.Search(ctx, query, docs, searchLimit)
	if err != nil {
		return nil, err
	}
	out := make([]tui.SearchHit, 0, len(hits))
	for _, h := range hits {
		out = append(out, tui.SearchHit{Clip: byID[h.ID], Excerpt: h.Excerpt})
	}
	return out, nil
}

func (a *app) record(ctx context.Context, word string) error {
	mac, err := a.recorder()
	if err != nil {
		return err
	}
	_, _, err = pocket.ControlRecording(ctx, mac, word)
	return err
}

func (a *app) delete(ctx context.Context, clip tui.Clip) error {
	mac, err := a.recorder()
	if err != nil {
		return err
	}
	return pocket.Delete(ctx, mac, clip.Date, clip.Name)
}

func audioPresent(path string) (bool, error) {
	folder, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return false, missingAudio(err)
	}
	if !folder.IsDir() {
		return false, fmt.Errorf("invalid recording directory: %s", filepath.Dir(path))
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return false, missingAudio(err)
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 {
		return false, fmt.Errorf("refusing to reuse or replace invalid audio: %s", path)
	}
	return true, nil
}

func missingAudio(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func sortClips(clips []tui.Clip) {
	sort.Slice(clips, func(i, j int) bool {
		if clips[i].Date != clips[j].Date {
			return clips[i].Date > clips[j].Date
		}
		return clips[i].Name > clips[j].Name
	})
}

func libraryRoot() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("POCKET_LIBRARY_DIR")); dir != "" {
		return filepath.Abs(dir)
	}
	base := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate the library directory: %w", err)
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Abs(filepath.Join(base, "pocket-go"))
}

func whisperXPath() string {
	if p := strings.TrimSpace(os.Getenv("POCKET_WHISPERX")); p != "" {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		venv := filepath.Join(home, "Projects", "whisperx", ".venv", "bin", "whisperx")
		if fi, err := os.Stat(venv); err == nil && fi.Mode().IsRegular() {
			return venv
		}
	}
	return "whisperx"
}

func wifiIface() string {
	if v := strings.TrimSpace(os.Getenv("POCKET_WIFI_IFACE")); v != "" {
		return v
	}
	return "wlan0"
}
