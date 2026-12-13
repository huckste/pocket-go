package tui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
)

// mode decides which pane owns the keyboard.
type mode int

const (
	modeBrowse mode = iota
	modeSearchInput
	modeSearchResults
	modeViewer
	modeConfirmDelete
)

// opKind identifies the running operation so its result can update the right
// state. Only one operation runs at a time; the UI never overlaps them.
type opKind int

const (
	opLoad opKind = iota
	opRefresh
	opDownload
	opTranscript
	opSummarize
	opSearch
	opRecord
	opDelete
)

// opDoneMsg carries one operation's result back to the event loop.
type opDoneMsg struct {
	kind   opKind
	clips  []Clip // opLoad
	clip   Clip   // opDownload/opTranscript/opSummarize/opDelete
	text   string // opTranscript/opSummarize
	hits   []SearchHit
	snap   Snapshot
	action string // opRecord: the control word that succeeded
	err    error
}

// startMsg kicks off the startup sequence. Init produces it and Update
// handles it, so every model mutation stays on the event-loop goroutine.
type startMsg struct{}

type runningOp struct {
	kind      opKind
	desc      string
	cancel    context.CancelFunc
	cancelled bool
	started   time.Time
}

type opProgressMsg struct {
	op    *runningOp
	stage string
}

type clockMsg struct{}

func tickClock() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return clockMsg{} })
}

type statusKind int

const (
	statusNone statusKind = iota
	statusBusy
	statusOK
	statusWarn
	statusErr
)

type model struct {
	actions Actions
	ctx     context.Context
	send    func(tea.Msg) // Run wires this to Program.Send

	width, height int

	local   []Clip
	device  []Clip
	clips   []Clip // merged view: device listing first, local-only after
	cursor  int
	listTop int

	snap     Snapshot
	haveSnap bool

	op *runningOp

	status     string
	statusKind statusKind

	mode mode

	query     string
	hits      []SearchHit
	hitCursor int

	viewTitle string
	viewText  string
	viewLines []string
	viewTop   int

	wg sync.WaitGroup
}

func newModel(ctx context.Context, actions Actions) *model {
	return &model{
		actions: actions,
		ctx:     ctx,
		width:   80,
		height:  24,
	}
}

func (m *model) Init() tea.Cmd {
	return func() tea.Msg { return startMsg{} }
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.rewrap()
		m.clampCursor()
		return m, nil
	case tea.KeyPressMsg:
		return m.keyPress(msg)
	case tea.PasteMsg:
		if m.mode == modeSearchInput {
			m.query += plainLine(msg.Content)
		}
	case startMsg:
		// Local inventory first: offline clips must be visible while the
		// connection to the recorder is being established.
		m.beginOp(opLoad, "loading local library", func(ctx context.Context) opDoneMsg {
			clips, err := m.actions.LoadLocal(ctx)
			return opDoneMsg{kind: opLoad, clips: clips, err: err}
		})
		return m, tickClock()
	case clockMsg:
		return m, tickClock()
	case opProgressMsg:
		if m.op == msg.op && !m.op.cancelled {
			m.op.desc = plainLine(msg.stage)
			m.setStatus(statusBusy, m.op.desc)
		}
	case opDoneMsg:
		return m.applyOpDone(msg)
	}
	return m, nil
}

// beginOp starts the single operation slot. It reports false when an
// operation is already running, so callers can surface the busy state.
func (m *model) beginOp(kind opKind, desc string, fn func(context.Context) opDoneMsg) bool {
	if m.op != nil {
		return false
	}
	ctx, cancel := context.WithCancel(m.ctx)
	op := &runningOp{kind: kind, desc: desc, cancel: cancel, started: time.Now()}
	m.op = op
	m.setStatus(statusBusy, desc)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ctx := context.WithValue(ctx, progressKey{}, func(stage string) {
			if m.send != nil {
				m.send(opProgressMsg{op: op, stage: stage})
			}
		})
		msg := fn(ctx)
		switch kind {
		case opDownload, opTranscript, opSummarize:
			if m.actions.LoadLocal != nil {
				msg.clips, _ = m.actions.LoadLocal(ctx)
			}
		}
		if m.send != nil {
			m.send(msg)
		}
	}()
	return true
}

func (m *model) cancelOp() {
	if m.op == nil {
		return
	}
	m.op.cancelled = true
	m.op.cancel()
	m.setStatus(statusWarn, "cancelling — waiting for cleanup")
}

// noteBusy tells the user why an action did not start.
func (m *model) noteBusy() {
	if m.op != nil && !m.op.cancelled {
		m.setStatus(statusBusy, m.op.desc+" still running")
	}
}

// shutdown cancels a running operation and waits for it to return. Run calls
// it after the program has exited; the event loop is gone by then, so the
// model needs no further synchronisation.
func (m *model) shutdown() {
	if m.op != nil {
		m.op.cancel()
		m.op = nil
	}
	m.wg.Wait()
}

func (m *model) applyOpDone(msg opDoneMsg) (tea.Model, tea.Cmd) {
	cancelled := m.op != nil && m.op.cancelled
	if m.op != nil {
		m.op.cancel() // release the derived context resources
		m.op = nil
	}
	if msg.clips != nil && msg.kind != opLoad {
		m.local = sanitizeClips(msg.clips)
		m.recompute()
	}

	if msg.err != nil {
		if cancelled {
			m.setStatus(statusWarn, "cancelled")
		} else {
			m.setStatus(statusErr, msg.err.Error())
		}
		switch msg.kind {
		case opLoad:
			// A failed local load must not stop the device refresh that
			// follows it, unless the user cancelled the startup itself.
			if !cancelled {
				m.refresh()
			}
		case opRefresh:
			if !cancelled {
				msg.snap.Online = false
				m.setSnapshot(msg.snap)
			}
		}
		return m, nil
	}

	switch msg.kind {
	case opLoad:
		m.local = sanitizeClips(msg.clips)
		m.recompute()
		if !cancelled {
			m.refresh()
		}

	case opRefresh:
		m.setSnapshot(msg.snap)
		m.setStatus(statusNone, "")

	case opDownload:
		m.setClipFlag(msg.clip, func(c *Clip) { c.Local = true })
		m.setStatus(statusOK, fmt.Sprintf("downloaded %s — copy is now local", clipLabel(msg.clip)))

	case opTranscript:
		m.setClipFlag(msg.clip, func(c *Clip) { c.Transcript = true })
		m.openViewer("transcript — "+clipLabel(msg.clip), msg.text)
		m.setStatus(statusNone, "")

	case opSummarize:
		m.setClipFlag(msg.clip, func(c *Clip) { c.Summary = true })
		m.openViewer("summary — "+clipLabel(msg.clip), msg.text)
		m.setStatus(statusNone, "")

	case opSearch:
		m.hits = sanitizeHits(msg.hits)
		m.hitCursor = 0
		m.mode = modeSearchResults
		m.setStatus(statusNone, "")

	case opRecord:
		m.applyRecordState(msg.action)
		m.setStatus(statusOK, recordDoneMsg(msg.action))
		if msg.action == "stop" {
			m.refresh()
		}

	case opDelete:
		m.removeClip(msg.clip)
		m.setStatus(statusOK, "deleted "+clipLabel(msg.clip)+" from the recorder")
	}
	return m, nil
}

func (m *model) setSnapshot(snapshot Snapshot) {
	m.snap, m.haveSnap = snapshot, true
	m.device = sanitizeClips(snapshot.Clips)
	m.recompute()
}

func recordDoneMsg(action string) string {
	switch action {
	case "start":
		return "recording started"
	case "stop":
		return "recording stopped"
	case "pause":
		return "recording paused"
	case "resume":
		return "recording resumed"
	}
	return "recording " + action
}

// refresh starts the device refresh operation, or notes the busy state.
func (m *model) refresh() {
	if !m.beginOp(opRefresh, "refreshing local and recorder listings", func(ctx context.Context) opDoneMsg {
		snap, err := m.actions.Refresh(ctx)
		return opDoneMsg{kind: opRefresh, snap: snap, err: err}
	}) {
		m.noteBusy()
	}
}

func (m *model) setStatus(k statusKind, s string) {
	m.statusKind, m.status = k, plainLine(s)
}

// applyRecordState keeps the header state in step with a verified recording
// transition. ControlRecording verifies the post-state before reporting
// success, so the optimistic word matches what the device now reports.
func (m *model) applyRecordState(action string) {
	switch action {
	case "start", "resume":
		m.snap.State = "recording"
	case "pause":
		m.snap.State = "paused"
	case "stop":
		m.snap.State = "idle"
	}
	m.haveSnap = true
}

func (m *model) keyPress(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "ctrl+c":
		if m.op != nil {
			m.cancelOp()
			return m, nil
		}
		return m, quitCmd()
	case "esc":
		if m.op != nil {
			m.cancelOp()
			return m, nil
		}
		return m.closeOverlay()
	}

	// In the search input every key, q included, is query text.
	if m.mode == modeSearchInput {
		return m.searchInputKey(k)
	}

	if k.String() == "q" {
		if m.mode == modeBrowse {
			return m, quitCmd()
		}
		return m.closeOverlay()
	}

	if m.mode == modeBrowse {
		return m.browseKey(k)
	}
	return m.overlayKey(k)
}

func quitCmd() tea.Cmd {
	return func() tea.Msg { return tea.Quit() }
}

func (m *model) browseKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case k.Code == tea.KeyUp || k.String() == "k":
		m.move(-1)
	case k.Code == tea.KeyDown || k.String() == "j":
		m.move(1)
	case k.Code == tea.KeyPgUp:
		m.movePage(-1)
	case k.Code == tea.KeyPgDown:
		m.movePage(1)
	case k.Code == tea.KeyHome:
		m.cursor = 0
		m.ensureListVisible()
	case k.Code == tea.KeyEnd:
		m.cursor = max(0, len(m.clips)-1)
		m.ensureListVisible()
	case k.String() == "enter":
		return m.openTranscript()
	case k.String() == "d":
		return m.startDownload(false)
	case k.String() == "w":
		return m.startDownload(true)
	case k.String() == "s":
		return m.startSummarize()
	case k.String() == "/":
		m.mode, m.query = modeSearchInput, ""
		m.setStatus(statusNone, "")
	case k.String() == "r":
		return m.recordToggle()
	case k.String() == "p":
		return m.recordPauseResume()
	case k.String() == "x":
		return m.askDelete()
	case k.String() == "R":
		m.refresh()
	}
	return m, nil
}

func (m *model) overlayKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.mode {
	case modeSearchResults:
		return m.searchResultsKey(k)
	case modeViewer:
		return m.viewerKey(k)
	case modeConfirmDelete:
		return m.confirmDeleteKey(k)
	}
	return m, nil
}

func (m *model) searchInputKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case k.String() == "backspace":
		r := []rune(m.query)
		if len(r) > 0 {
			m.query = string(r[:len(r)-1])
		}
	case len(k.Text) > 0:
		m.query += plainLine(k.Text)
	case k.String() == "enter":
		if strings.TrimSpace(m.query) == "" {
			m.setStatus(statusWarn, "type a query first")
			return m, nil
		}
		return m.startSearch()
	}
	return m, nil
}

func (m *model) startSearch() (tea.Model, tea.Cmd) {
	query := strings.TrimSpace(m.query)
	if !m.beginOp(opSearch, "searching: "+query, func(ctx context.Context) opDoneMsg {
		hits, err := m.actions.Search(ctx, query)
		return opDoneMsg{kind: opSearch, hits: hits, err: err}
	}) {
		m.noteBusy()
	}
	return m, nil
}

func (m *model) searchResultsKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case k.Code == tea.KeyUp || k.String() == "k":
		if m.hitCursor > 0 {
			m.hitCursor--
		}
	case k.Code == tea.KeyDown || k.String() == "j":
		if m.hitCursor < len(m.hits)-1 {
			m.hitCursor++
		}
	case k.String() == "enter":
		if len(m.hits) == 0 {
			m.setStatus(statusWarn, "no results")
			return m, nil
		}
		return m.openTranscriptOf(m.hits[m.hitCursor].Clip)
	case k.String() == "/":
		m.mode = modeSearchInput
		m.setStatus(statusNone, "")
	}
	return m, nil
}

func (m *model) viewerKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch {
	case k.Code == tea.KeyUp || k.String() == "k":
		m.viewTop = max(0, m.viewTop-1)
	case k.Code == tea.KeyDown || k.String() == "j":
		m.viewTop = min(m.viewBottom(), m.viewTop+1)
	case k.Code == tea.KeyPgUp:
		m.viewTop = max(0, m.viewTop-m.pageSize())
	case k.Code == tea.KeyPgDown:
		m.viewTop = min(m.viewBottom(), m.viewTop+m.pageSize())
	case k.Code == tea.KeyHome:
		m.viewTop = 0
	case k.Code == tea.KeyEnd:
		m.viewTop = m.viewBottom()
	}
	return m, nil
}

func (m *model) confirmDeleteKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "y":
		return m.startDelete()
	case "n":
		m.mode = modeBrowse
		m.setStatus(statusNone, "")
	}
	return m, nil
}

func (m *model) closeOverlay() (tea.Model, tea.Cmd) {
	switch m.mode {
	case modeSearchInput:
		m.mode, m.query = modeBrowse, ""
	case modeSearchResults:
		m.mode, m.hits = modeBrowse, nil
	case modeViewer:
		m.mode, m.viewTitle, m.viewText, m.viewLines = modeBrowse, "", "", nil
	case modeConfirmDelete:
		m.mode = modeBrowse
		m.setStatus(statusNone, "")
	}
	return m, nil
}

// move changes the clip selection and keeps it visible.
func (m *model) move(delta int) {
	if len(m.clips) == 0 {
		return
	}
	m.cursor = clamp(m.cursor+delta, 0, len(m.clips)-1)
	m.ensureListVisible()
}

func (m *model) movePage(delta int) {
	if len(m.clips) == 0 {
		return
	}
	m.cursor = clamp(m.cursor+delta*m.pageSize(), 0, len(m.clips)-1)
	m.ensureListVisible()
}

func (m *model) ensureListVisible() {
	rows := m.pageSize()
	if m.cursor < m.listTop {
		m.listTop = m.cursor
	}
	if m.cursor >= m.listTop+rows {
		m.listTop = m.cursor - rows + 1
	}
	if m.listTop < 0 {
		m.listTop = 0
	}
}

func (m *model) clampCursor() {
	m.cursor = clamp(m.cursor, 0, max(0, len(m.clips)-1))
	m.ensureListVisible()
}

func clamp(v, lo, hi int) int {
	return max(lo, min(hi, v))
}

func (m *model) pageSize() int {
	legendRows := strings.Count(m.legend(max(1, m.width)), "\n") + 1
	return max(1, m.height-3-legendRows)
}

func (m *model) viewBottom() int {
	return max(0, len(m.viewLines)-m.pageSize())
}

// selected returns the clip under the cursor.
func (m *model) selected() (Clip, bool) {
	if m.cursor < 0 || m.cursor >= len(m.clips) {
		return Clip{}, false
	}
	return m.clips[m.cursor], true
}

func (m *model) openTranscript() (tea.Model, tea.Cmd) {
	clip, ok := m.selected()
	if !ok {
		m.setStatus(statusWarn, "no clips yet")
		return m, nil
	}
	return m.openTranscriptOf(clip)
}

func (m *model) openTranscriptOf(clip Clip) (tea.Model, tea.Cmd) {
	if !m.beginOp(opTranscript, "checking for a saved transcript", func(ctx context.Context) opDoneMsg {
		text, err := m.actions.Transcript(ctx, clip)
		return opDoneMsg{kind: opTranscript, clip: clip, text: text, err: err}
	}) {
		m.noteBusy()
	}
	return m, nil
}

func (m *model) startSummarize() (tea.Model, tea.Cmd) {
	clip, ok := m.selected()
	if !ok {
		m.setStatus(statusWarn, "no clips yet")
		return m, nil
	}
	if !m.beginOp(opSummarize, "summarizing "+clipLabel(clip), func(ctx context.Context) opDoneMsg {
		text, err := m.actions.Summarize(ctx, clip)
		return opDoneMsg{kind: opSummarize, clip: clip, text: text, err: err}
	}) {
		m.noteBusy()
	}
	return m, nil
}

// startDownload downloads the selected clip. Download and delete are only
// offered for clips the recorder actually holds (Remote true).
func (m *model) startDownload(wifi bool) (tea.Model, tea.Cmd) {
	clip, ok := m.selected()
	if !ok {
		m.setStatus(statusWarn, "no clips yet")
		return m, nil
	}
	if !clip.Remote {
		m.setStatus(statusErr, clipLabel(clip)+" is local only — download needs it on the recorder")
		return m, nil
	}
	how := "BLE"
	if wifi {
		how = "Wi-Fi"
	}
	if !m.beginOp(opDownload, fmt.Sprintf("downloading %s via %s", clipLabel(clip), how), func(ctx context.Context) opDoneMsg {
		err := m.actions.Download(ctx, clip, wifi)
		return opDoneMsg{kind: opDownload, clip: clip, err: err}
	}) {
		m.noteBusy()
	}
	return m, nil
}

// recordToggle is the r key: start when idle or unknown, stop when the
// device is recording or paused.
func (m *model) recordToggle() (tea.Model, tea.Cmd) {
	if m.haveSnap && !m.snap.Online {
		m.setStatus(statusErr, "recorder offline")
		return m, nil
	}
	word := "start"
	if m.snap.State == "recording" || m.snap.State == "paused" {
		word = "stop"
	}
	return m.runRecord(word)
}

// recordPauseResume is the p key: pause while recording, resume while
// paused.
func (m *model) recordPauseResume() (tea.Model, tea.Cmd) {
	if m.haveSnap && !m.snap.Online {
		m.setStatus(statusErr, "recorder offline")
		return m, nil
	}
	var word string
	switch m.snap.State {
	case "recording":
		word = "pause"
	case "paused":
		word = "resume"
	default:
		m.setStatus(statusWarn, "recorder is idle — press r to start")
		return m, nil
	}
	return m.runRecord(word)
}

func (m *model) runRecord(word string) (tea.Model, tea.Cmd) {
	if !m.beginOp(opRecord, "recording: "+word, func(ctx context.Context) opDoneMsg {
		err := m.actions.Record(ctx, word)
		return opDoneMsg{kind: opRecord, action: word, err: err}
	}) {
		m.noteBusy()
	}
	return m, nil
}

func (m *model) askDelete() (tea.Model, tea.Cmd) {
	if m.op != nil {
		m.noteBusy()
		return m, nil
	}
	clip, ok := m.selected()
	if !ok {
		m.setStatus(statusWarn, "no clips yet")
		return m, nil
	}
	if !clip.Remote {
		m.setStatus(statusErr, clipLabel(clip)+" is local only — nothing to delete on the recorder")
		return m, nil
	}
	m.mode = modeConfirmDelete
	m.setStatus(statusWarn, fmt.Sprintf("delete %s from the recorder?  (y/N)", clipLabel(clip)))
	return m, nil
}

func (m *model) startDelete() (tea.Model, tea.Cmd) {
	clip, ok := m.selected()
	if !ok {
		m.mode = modeBrowse
		return m, nil
	}
	m.mode = modeBrowse
	if !m.beginOp(opDelete, "deleting "+clipLabel(clip), func(ctx context.Context) opDoneMsg {
		err := m.actions.Delete(ctx, clip)
		return opDoneMsg{kind: opDelete, clip: clip, err: err}
	}) {
		m.noteBusy()
	}
	return m, nil
}

func (m *model) openViewer(title, text string) {
	m.mode = modeViewer
	m.viewTitle = title
	m.viewText = plainText(text)
	m.rewrap()
	m.viewTop = 0
}

// rewrap refits the viewer text to the current width and keeps the scroll
// position valid.
func (m *model) rewrap() {
	if m.viewText == "" {
		m.viewLines = nil
		return
	}
	m.viewLines = wrapText(m.viewText, max(1, m.width))
	m.viewTop = clamp(m.viewTop, 0, m.viewBottom())
}

// recompute rebuilds the merged clip list from the local inventory and the
// last device listing, then keeps the selection valid.
func (m *model) recompute() {
	m.clips = mergeClips(m.local, m.device)
	m.clampCursor()
}

// setClipFlag updates one clip's cached-artefact flags in both source lists.
func (m *model) setClipFlag(target Clip, fn func(*Clip)) {
	apply := func(list []Clip) []Clip {
		for i := range list {
			if sameClip(list[i], target) {
				fn(&list[i])
			}
		}
		return list
	}
	m.local = apply(m.local)
	m.device = apply(m.device)
	m.recompute()
}

// removeClip drops a clip from the device listing; a local copy, if any,
// remains visible as a local-only clip.
func (m *model) removeClip(target Clip) {
	keep := m.device[:0]
	for _, c := range m.device {
		if sameClip(c, target) {
			if !c.Local && !c.Transcript && !c.Summary {
				continue
			}
			c.Remote = false
		}
		keep = append(keep, c)
	}
	m.device = keep
	m.recompute()
}

func sameClip(a, b Clip) bool {
	return a.Date == b.Date && a.Name == b.Name
}

func clipLabel(c Clip) string {
	switch {
	case c.Date == "" && c.Name == "":
		return "(unknown clip)"
	case c.Date == "":
		return c.Name
	case c.Name == "":
		return c.Date
	}
	return c.Date + " " + c.Name
}

func sanitizeClips(clips []Clip) []Clip {
	for i := range clips {
		clips[i].Date = plainLine(clips[i].Date)
		clips[i].Name = plainLine(clips[i].Name)
	}
	return clips
}

func sanitizeHits(hits []SearchHit) []SearchHit {
	for i := range hits {
		hits[i].Excerpt = plainLine(hits[i].Excerpt)
		hits[i].Clip.Date = plainLine(hits[i].Clip.Date)
		hits[i].Clip.Name = plainLine(hits[i].Clip.Name)
	}
	return hits
}

// Merge the initial local inventory with the latest snapshot.
func mergeClips(local, device []Clip) []Clip {
	type key struct{ date, name string }

	localIdx := make(map[key]Clip, len(local))
	for _, c := range local {
		localIdx[key{c.Date, c.Name}] = c
	}

	out := make([]Clip, 0, len(device)+len(local))
	seen := make(map[key]bool, len(device)+len(local))
	for _, c := range device {
		k := key{c.Date, c.Name}
		seen[k] = true
		if l, ok := localIdx[k]; ok {
			c.Local = c.Local || l.Local
			c.Transcript = c.Transcript || l.Transcript
			c.Summary = c.Summary || l.Summary
		}
		out = append(out, c)
	}
	for _, c := range local {
		k := key{c.Date, c.Name}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, c)
	}
	return out
}
