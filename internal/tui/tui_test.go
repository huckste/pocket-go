package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// harness drives a model without a terminal: op goroutines deliver their
// result through send, and the test pumps them back through Update.
type harness struct {
	m    *model
	msgs chan tea.Msg
}

func newHarness(t *testing.T, actions Actions) *harness {
	t.Helper()
	m := newModel(context.Background(), actions)
	msgs := make(chan tea.Msg, 32)
	m.send = func(msg tea.Msg) { msgs <- msg }
	return &harness{m: m, msgs: msgs}
}

// start runs the startup sequence: Init produces startMsg, which begins the
// local-load op; its completion begins the refresh op.
func (h *harness) start(t *testing.T) {
	t.Helper()
	cmd := h.m.Init()
	if cmd == nil {
		t.Fatal("Init returned no command")
	}
	h.m.Update(cmd())
}

// pump delivers n operation results to Update.
func (h *harness) pump(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case msg := <-h.msgs:
			h.m.Update(msg)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for operation result %d/%d", i+1, n)
		}
	}
}

func (h *harness) key(t *testing.T, k tea.KeyPressMsg) {
	t.Helper()
	h.m.Update(k)
}

func printable(s string) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: rune(s[0]), Text: s}
}

var keyEsc = tea.KeyPressMsg{Code: tea.KeyEsc}
var keyCtrlC = tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
var keyEnter = tea.KeyPressMsg{Code: tea.KeyEnter}
var keyBackspace = tea.KeyPressMsg{Code: tea.KeyBackspace}
var keyDown = tea.KeyPressMsg{Code: tea.KeyDown}

// viewText returns the rendered view with escape codes stripped, so tests
// assert on what the user can read.
func viewText(t *testing.T, h *harness) string {
	t.Helper()
	return ansi.Strip(h.m.View().Content)
}

func clipA() Clip { return Clip{Date: "2026-12-12", Name: "clip-a", Duration: 65} }
func clipB() Clip { return Clip{Date: "2026-12-11", Name: "clip-b", Duration: 30} }

// remoteClip is a clip that exists on the recorder.
func remoteClip() Clip {
	c := clipA()
	c.Remote = true
	return c
}

// offlineActions returns the minimal action set for tests that do not
// exercise a particular operation: empty local library, unreachable recorder.
func offlineActions() Actions {
	return Actions{
		LoadLocal: func(context.Context) ([]Clip, error) { return nil, nil },
		Refresh:   func(context.Context) (Snapshot, error) { return Snapshot{}, errors.New("offline") },
	}
}

func TestStartupShowsLocalClipsWhileOffline(t *testing.T) {
	var loadCalls, refreshCalls, downloadCalls, deleteCalls int
	actions := Actions{
		LoadLocal: func(context.Context) ([]Clip, error) {
			loadCalls++
			return []Clip{clipA(), clipB()}, nil
		},
		Refresh: func(context.Context) (Snapshot, error) {
			refreshCalls++
			return Snapshot{}, errors.New("recorder unreachable")
		},
		Download: func(context.Context, Clip, bool) error {
			downloadCalls++
			return nil
		},
		Delete: func(context.Context, Clip) error {
			deleteCalls++
			return nil
		},
	}

	h := newHarness(t, actions)
	h.start(t)
	h.pump(t, 2) // local load, then refresh failure

	if loadCalls != 1 || refreshCalls != 1 {
		t.Fatalf("LoadLocal/Refresh calls = %d/%d, want 1/1", loadCalls, refreshCalls)
	}
	view := viewText(t, h)
	for _, want := range []string{"clip-a", "clip-b", "recorder unreachable", "offline", "2 clips"} {
		if !strings.Contains(view, want) {
			t.Errorf("view missing %q:\n%s", want, view)
		}
	}

	// Local-only clips must never offer download or delete.
	h.key(t, printable("d"))
	h.key(t, printable("x"))
	if downloadCalls != 0 || deleteCalls != 0 {
		t.Fatalf("download/delete invoked for local-only clips: %d/%d", downloadCalls, deleteCalls)
	}
	if h.m.mode != modeBrowse {
		t.Fatalf("mode = %v after refused delete, want browse", h.m.mode)
	}
	if !strings.Contains(h.m.status, "local only") {
		t.Errorf("status = %q, want a local-only explanation", h.m.status)
	}
}

func TestSuccessfulRefreshMergesDeviceListing(t *testing.T) {
	actions := Actions{
		LoadLocal: func(context.Context) ([]Clip, error) {
			c := clipA()
			c.Local, c.Transcript = true, true // local inventory flags
			return []Clip{c}, nil
		},
		Refresh: func(context.Context) (Snapshot, error) {
			a := remoteClip()
			b := remoteClip()
			b.Date, b.Name = clipB().Date, clipB().Name
			return Snapshot{Battery: 87, State: "idle", Online: true, Clips: []Clip{a, b}}, nil
		},
	}

	h := newHarness(t, actions)
	h.start(t)
	h.pump(t, 2)

	if !h.m.haveSnap || !h.m.snap.Online {
		t.Fatal("snapshot not marked online after successful refresh")
	}
	if got := len(h.m.clips); got != 2 {
		t.Fatalf("clip count = %d, want 2", got)
	}
	merged := h.m.clips[0]
	if !merged.Remote || !merged.Local || !merged.Transcript {
		t.Errorf("merged clip flags = %+v, want Remote+Local+Transcript", merged)
	}
	if !h.m.clips[1].Remote || h.m.clips[1].Local {
		t.Errorf("device-only clip flags = %+v, want R only", h.m.clips[1])
	}

	view := viewText(t, h)
	for _, want := range []string{"batt 87%", "online", "idle", "LRT", "2 clips"} {
		if !strings.Contains(view, want) {
			t.Errorf("view missing %q:\n%s", want, view)
		}
	}
}

func TestRefreshKeepsLocalOnlyClipsLocalAndClearsEmptyRecorder(t *testing.T) {
	m := newModel(context.Background(), Actions{})
	local := clipB()
	local.Transcript = true
	m.Update(opDoneMsg{kind: opRefresh, snap: Snapshot{Online: true, Clips: []Clip{remoteClip(), local}}})
	if len(m.clips) != 2 || m.clips[1].Remote || m.clips[1].Local || !m.clips[1].Transcript {
		t.Fatalf("merged inventory mislabels a transcript-only clip: %+v", m.clips)
	}
	m.Update(opDoneMsg{kind: opRefresh, snap: Snapshot{Online: true, Clips: []Clip{local}}})
	if len(m.clips) != 1 || m.clips[0].Remote {
		t.Fatalf("empty recorder still shows remote clips: %+v", m.clips)
	}
}

func TestDeletingRecorderCopyKeepsDownloadVisible(t *testing.T) {
	m := newModel(context.Background(), Actions{})
	clip := remoteClip()
	m.Update(opDoneMsg{kind: opRefresh, snap: Snapshot{Online: true, Clips: []Clip{clip}}})
	m.Update(opDoneMsg{kind: opDownload, clip: clip})
	m.Update(opDoneMsg{kind: opDelete, clip: clip})
	if len(m.clips) != 1 || m.clips[0].Remote || !m.clips[0].Local {
		t.Fatalf("download should remain visible as local-only after deletion: %+v", m.clips)
	}
}

func TestSearchFlowOpensOriginalTranscript(t *testing.T) {
	var gotQuery string
	var gotClip Clip
	hits := []SearchHit{
		{Clip: remoteClip(), Excerpt: "…the quarterly budget…"},
		{Clip: clipB(), Excerpt: "…lunch ideas…"},
	}
	actions := Actions{
		LoadLocal: func(context.Context) ([]Clip, error) { return nil, nil },
		Refresh:   func(context.Context) (Snapshot, error) { return Snapshot{}, errors.New("offline") },
		Search: func(_ context.Context, q string) ([]SearchHit, error) {
			gotQuery = q
			return hits, nil
		},
		Transcript: func(_ context.Context, c Clip) (string, error) {
			gotClip = c
			return "transcript of " + c.Name, nil
		},
	}

	h := newHarness(t, actions)
	h.start(t)
	h.pump(t, 2)

	h.key(t, printable("/"))
	if h.m.mode != modeSearchInput {
		t.Fatalf("mode after / = %v, want search input", h.m.mode)
	}
	h.key(t, printable("m"))
	h.key(t, printable("x"))
	h.key(t, keyBackspace) // query becomes "m"
	h.key(t, keyEnter)     // submit search
	h.pump(t, 1)

	if gotQuery != "m" {
		t.Errorf("search query = %q, want %q", gotQuery, "m")
	}
	if h.m.mode != modeSearchResults {
		t.Fatalf("mode after search = %v, want search results", h.m.mode)
	}
	view := viewText(t, h)
	if !strings.Contains(view, "search: m — 2 results") {
		t.Errorf("view missing results header:\n%s", view)
	}
	if !strings.Contains(view, "quarterly budget") {
		t.Errorf("view missing excerpt:\n%s", view)
	}

	h.key(t, keyEnter) // open the original transcript of hit 1
	h.pump(t, 1)
	if h.m.mode != modeViewer {
		t.Fatalf("mode after enter on hit = %v, want viewer", h.m.mode)
	}
	if gotClip.Name != "clip-a" {
		t.Errorf("transcript opened for %+v, want clip-a", gotClip)
	}
	if !strings.Contains(viewText(t, h), "transcript of clip-a") {
		t.Errorf("viewer does not show transcript:\n%s", viewText(t, h))
	}

	h.key(t, keyEsc) // close viewer, back to browse
	if h.m.mode != modeBrowse {
		t.Fatalf("mode after esc = %v, want browse", h.m.mode)
	}
}

func TestSearchErrorStaysInInputMode(t *testing.T) {
	actions := Actions{
		LoadLocal: func(context.Context) ([]Clip, error) { return nil, nil },
		Refresh:   func(context.Context) (Snapshot, error) { return Snapshot{}, errors.New("offline") },
		Search:    func(context.Context, string) ([]SearchHit, error) { return nil, errors.New("embeddings unavailable") },
	}
	h := newHarness(t, actions)
	h.start(t)
	h.pump(t, 2)

	h.key(t, printable("/"))
	h.key(t, printable("q"))
	h.key(t, keyEnter)
	h.pump(t, 1)

	if h.m.mode != modeSearchInput {
		t.Fatalf("mode after failed search = %v, want search input", h.m.mode)
	}
	if !strings.Contains(h.m.status, "embeddings unavailable") {
		t.Errorf("status = %q, want the search error", h.m.status)
	}
	if h.m.query != "q" {
		t.Errorf("query = %q, want it preserved for retry", h.m.query)
	}
}

func TestDeleteConfirmationNamesTheClip(t *testing.T) {
	var mu sync.Mutex
	var deleted []Clip
	actions := Actions{
		LoadLocal: func(context.Context) ([]Clip, error) { return nil, nil },
		Refresh: func(context.Context) (Snapshot, error) {
			return Snapshot{Online: true, State: "idle", Clips: []Clip{remoteClip(), func() Clip {
				b := remoteClip()
				b.Date, b.Name = clipB().Date, clipB().Name
				return b
			}()}}, nil
		},
		Delete: func(_ context.Context, c Clip) error {
			mu.Lock()
			defer mu.Unlock()
			deleted = append(deleted, c)
			return nil
		},
	}

	h := newHarness(t, actions)
	h.start(t)
	h.pump(t, 2)

	h.key(t, printable("x")) // ask to delete clip-a (cursor starts at 0)
	if h.m.mode != modeConfirmDelete {
		t.Fatalf("mode after x = %v, want confirm", h.m.mode)
	}
	if !strings.Contains(h.m.status, "clip-a") || !strings.Contains(h.m.status, "(y/N)") {
		t.Errorf("confirmation = %q, want it to name clip-a", h.m.status)
	}

	h.key(t, printable("n")) // refuse
	if h.m.mode != modeBrowse {
		t.Fatalf("mode after n = %v, want browse", h.m.mode)
	}
	mu.Lock()
	n := len(deleted)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("Delete invoked after refusal: %d", n)
	}

	h.key(t, keyDown) // select clip-b
	h.key(t, printable("x"))
	h.key(t, printable("y"))
	h.pump(t, 1)

	mu.Lock()
	defer mu.Unlock()
	if len(deleted) != 1 || deleted[0].Name != "clip-b" {
		t.Fatalf("deleted = %+v, want exactly clip-b", deleted)
	}
	if len(h.m.clips) != 1 || h.m.clips[0].Name != "clip-a" {
		t.Errorf("clips after delete = %+v, want only clip-a", h.m.clips)
	}
}

func TestCancelKeepsBusyUntilCallbackReturns(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	var calls int32
	var mu sync.Mutex
	actions := offlineActions()
	actions.Refresh = func(context.Context) (Snapshot, error) {
		// The offline snapshot still carries the known listing.
		return Snapshot{Online: false, Clips: []Clip{remoteClip()}}, errors.New("recorder unreachable")
	}
	actions.Download = func(ctx context.Context, c Clip, wifi bool) error {
		mu.Lock()
		calls++
		mu.Unlock()
		once.Do(func() { close(started) })
		<-ctx.Done() // a well-behaved callback honours cancellation
		return ctx.Err()
	}

	h := newHarness(t, actions)
	h.start(t)
	h.pump(t, 2)

	h.key(t, printable("d"))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("download callback never started")
	}
	if h.m.op == nil {
		t.Fatal("model not busy while download runs")
	}

	h.key(t, keyEsc) // cancel: busy must remain until the callback returns
	if h.m.op == nil {
		t.Fatal("model stopped being busy after cancel")
	}
	if !strings.Contains(h.m.status, "cancelling") {
		t.Errorf("status = %q, want a cancelling message", h.m.status)
	}

	// A second download attempt while busy must not reach the callback again.
	h.key(t, printable("d"))
	h.pump(t, 1)

	if h.m.op != nil {
		t.Fatal("model still busy after the cancelled op returned")
	}
	if !strings.Contains(h.m.status, "cancelled") {
		t.Errorf("status = %q, want cancelled", h.m.status)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("Download invoked %d times, want 1", calls)
	}
}

func TestShutdownWaitsForStartedCallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{}, 4)
	actions := Actions{
		LoadLocal: func(context.Context) ([]Clip, error) { return nil, nil },
		Refresh:   func(context.Context) (Snapshot, error) { return Snapshot{}, errors.New("offline") },
		Download: func(ctx context.Context, c Clip, wifi bool) error {
			<-ctx.Done() // cleanup path: leave the AP, close the session…
			returned <- struct{}{}
			return ctx.Err()
		},
	}

	m := newModel(ctx, actions)
	m.send = func(tea.Msg) {}
	h := &harness{m: m, msgs: make(chan tea.Msg, 32)}

	h.key(t, printable("d")) // needs a remote clip selected
	if m.op != nil {
		t.Fatal("download should have been refused for an empty inventory")
	}

	// Seed a device clip, select it, then start a download and shut down.
	m.device = []Clip{remoteClip()}
	m.recompute()
	h.key(t, printable("d"))
	if m.op == nil {
		t.Fatal("download op did not start")
	}

	cancel() // external shutdown: cancel and wait for the callback
	m.shutdown()
	select {
	case <-returned:
	default:
		t.Fatal("shutdown returned before the started callback finished")
	}
}

func TestQuitKeyRequestsQuit(t *testing.T) {
	h := newHarness(t, offlineActions())
	h.start(t)

	_, cmd := h.m.Update(printable("q"))
	if cmd == nil {
		t.Fatal("q produced no command")
	}
	msg := cmd()
	if _, ok := msg.(tea.QuitMsg); !ok {
		t.Fatalf("q command produced %T, want tea.QuitMsg", msg)
	}
}

func TestOfflineLocalArtefactsStillWork(t *testing.T) {
	actions := Actions{
		LoadLocal: func(context.Context) ([]Clip, error) {
			c := clipA()
			c.Local = true
			return []Clip{c}, nil
		},
		Refresh:    func(context.Context) (Snapshot, error) { return Snapshot{}, errors.New("recorder unreachable") },
		Transcript: func(_ context.Context, c Clip) (string, error) { return "cached transcript", nil },
		Summarize:  func(_ context.Context, c Clip) (string, error) { return "cached summary", nil },
		Search: func(_ context.Context, q string) ([]SearchHit, error) {
			return []SearchHit{{Clip: clipA(), Excerpt: "hit for " + q}}, nil
		},
	}
	h := newHarness(t, actions)
	h.start(t)
	h.pump(t, 2)

	h.key(t, keyEnter) // transcript
	h.pump(t, 1)
	if !strings.Contains(viewText(t, h), "cached transcript") {
		t.Errorf("transcript not shown offline:\n%s", viewText(t, h))
	}
	h.key(t, keyEsc)

	h.key(t, printable("s")) // summary
	h.pump(t, 1)
	if !strings.Contains(viewText(t, h), "cached summary") {
		t.Errorf("summary not shown offline:\n%s", viewText(t, h))
	}
	h.key(t, keyEsc)

	h.key(t, printable("/"))
	h.key(t, printable("z"))
	h.key(t, keyEnter)
	h.pump(t, 1)
	if h.m.mode != modeSearchResults {
		t.Fatalf("mode = %v, want search results", h.m.mode)
	}
	if !strings.Contains(viewText(t, h), "hit for z") {
		t.Errorf("search result missing:\n%s", viewText(t, h))
	}
}

func TestLongInventoryScrolls(t *testing.T) {
	var clips []Clip
	for i := range 50 {
		clips = append(clips, Clip{
			Date:     fmt.Sprintf("2026-01-%02d", i%28+1),
			Name:     fmt.Sprintf("clip-%02d", i),
			Duration: i,
		})
	}
	actions := offlineActions()
	actions.LoadLocal = func(context.Context) ([]Clip, error) { return clips, nil }

	h := newHarness(t, actions)
	h.start(t)
	h.pump(t, 2) // load + failed refresh

	if !strings.Contains(viewText(t, h), "clip-00") || strings.Contains(viewText(t, h), "clip-49") {
		t.Fatalf("initial window wrong:\n%s", viewText(t, h))
	}

	h.key(t, tea.KeyPressMsg{Code: tea.KeyEnd})
	if !strings.Contains(viewText(t, h), "clip-49") || strings.Contains(viewText(t, h), "clip-00") {
		t.Fatalf("end did not scroll to the last clip:\n%s", viewText(t, h))
	}

	h.key(t, tea.KeyPressMsg{Code: tea.KeyHome})
	if !strings.Contains(viewText(t, h), "clip-00") {
		t.Fatalf("home did not scroll back:\n%s", viewText(t, h))
	}
}

func TestViewerEndShowsLastFullPage(t *testing.T) {
	h := newHarness(t, Actions{})
	h.m.Update(tea.WindowSizeMsg{Width: 80, Height: 10})
	h.m.openViewer("transcript", strings.Repeat("earlier line\n", 30)+"last line")
	h.key(t, tea.KeyPressMsg{Code: tea.KeyEnd})
	h.key(t, keyDown)
	if view := viewText(t, h); !strings.Contains(view, "last line") || strings.Count(view, "earlier line") != 5 {
		t.Fatalf("want the last six lines:\n%s", view)
	}
	h.m.Update(tea.WindowSizeMsg{Width: 80, Height: 12})
	if view := viewText(t, h); !strings.Contains(view, "last line") || strings.Count(view, "earlier line") != 7 {
		t.Fatalf("want the last eight lines after resizing:\n%s", view)
	}
}

func TestTranscriptShowsStageAndClearsItWhenDone(t *testing.T) {
	actions := offlineActions()
	actions.LoadLocal = func(context.Context) ([]Clip, error) { return []Clip{clipA()}, nil }
	actions.Transcript = func(ctx context.Context, _ Clip) (string, error) {
		ReportProgress(ctx, "running WhisperX")
		return "finished transcript", nil
	}
	h := newHarness(t, actions)
	h.start(t)
	h.pump(t, 2)
	h.key(t, keyEnter)
	h.pump(t, 1)
	if view := viewText(t, h); !strings.Contains(view, "running WhisperX") || !strings.Contains(view, "esc cancels") {
		t.Fatalf("missing progress: %s", view)
	}
	h.pump(t, 1)
	if view := viewText(t, h); !strings.Contains(view, "finished transcript") || strings.Contains(view, "running WhisperX") {
		t.Fatalf("stale progress after transcript opened: %s", view)
	}
}

func TestPlainTextStripsUntrustedText(t *testing.T) {
	// Escape sequences, OSC clipboard/title/hyperlink payloads, NUL, CR and
	// tabs must not survive; newlines must.
	in := "ok \x1b[1mbold\x1b[0m \x1b]8;;http://evil\x07link\x1b]8;;\x07\r\n\x00ctrl\ttab"
	if got, want := plainText(in), "ok bold link\nctrltab"; got != want {
		t.Errorf("plainText(%q) = %q, want %q", in, got, want)
	}
}

func TestWrapTextHardWraps(t *testing.T) {
	got := wrapText("abcd\nef", 2)
	want := []string{"ab", "cd", "ef"}
	if len(got) != len(want) {
		t.Fatalf("wrapText = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("wrapText = %q, want %q", got, want)
		}
	}
}

func TestCtrlCCancelsOperationButQuitsWhenIdle(t *testing.T) {
	// Idle: Ctrl+C asks the program to quit.
	h := newHarness(t, offlineActions())
	h.start(t)
	h.pump(t, 2)
	_, cmd := h.m.Update(keyCtrlC)
	if cmd == nil {
		t.Fatal("ctrl+c while idle produced no command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("ctrl+c while idle produced %T, want tea.QuitMsg", cmd())
	}

	// Busy: Ctrl+C cancels the operation instead of quitting.
	started := make(chan struct{})
	var once sync.Once
	actions := offlineActions()
	actions.Download = func(ctx context.Context, c Clip, wifi bool) error {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return ctx.Err()
	}
	h2 := newHarness(t, actions)
	h2.m.device = []Clip{remoteClip()}
	h2.m.recompute()

	h2.key(t, printable("d"))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("download callback never started")
	}
	h2.key(t, keyCtrlC)
	if h2.m.op == nil {
		t.Fatal("ctrl+c while busy did not keep the operation pending")
	}
	h2.pump(t, 1)
	if h2.m.op != nil {
		t.Fatal("model still busy after the cancelled op returned")
	}
	if !strings.Contains(h2.m.status, "cancelled") {
		t.Errorf("status = %q, want cancelled", h2.m.status)
	}
}
