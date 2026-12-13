// Package tui is the Pocket Go terminal UI: inventory browsing, BLE/Wi-Fi
// downloads, recording control, transcription, summarisation and semantic
// search. It owns presentation and input only — every operation that touches
// the recorder, the local library or a local model is injected through
// Actions, and the UI never runs two of them at once.
package tui

import (
	"context"

	tea "charm.land/bubbletea/v2"
)

// Clip is one recording. Remote reports it exists on the recorder, Local that
// a copy is in the local library; Transcript and Summary report cached local
// artefacts. Download and delete are only offered for Remote clips.
type Clip struct {
	Date, Name                         string
	Duration                           int
	Remote, Local, Transcript, Summary bool
}

// Snapshot is one read of the recorder's status. When the recorder cannot be
// reached, Refresh returns a Snapshot with Online false and whatever listing
// is known, alongside the error.
type Snapshot struct {
	Battery int
	State   string
	Clips   []Clip
	Online  bool
}

// SearchHit is one semantic search result: the clip it matched and the
// excerpt from its transcript.
type SearchHit struct {
	Clip    Clip
	Excerpt string
}

// Actions are the operations the UI invokes. Each function receives a context
// that is cancelled when the user cancels the operation (Esc or Ctrl+C) or
// when the UI shuts down; implementations must honour it and complete any
// device cleanup before returning. Run waits for a started operation to
// return before it returns, so shutdown cleanup (e.g. leaving the recorder
// access point) always completes.
type Actions struct {
	LoadLocal  func(context.Context) ([]Clip, error)
	Refresh    func(context.Context) (Snapshot, error)
	Download   func(context.Context, Clip, bool) error
	Transcript func(context.Context, Clip) (string, error)
	Summarize  func(context.Context, Clip) (string, error)
	Search     func(context.Context, string) ([]SearchHit, error)
	Record     func(context.Context, string) error
	Delete     func(context.Context, Clip) error
}

type progressKey struct{}

// ReportProgress updates the active operation's status from an action callback.
func ReportProgress(ctx context.Context, stage string) {
	if report, ok := ctx.Value(progressKey{}).(func(string)); ok {
		report(stage)
	}
}

// Run starts the TUI and blocks until it quits. Cancelling ctx shuts the UI
// down from the outside. On any shutdown Run cancels a running operation and
// waits for it to return, so device cleanup completes before Run returns.
func Run(ctx context.Context, actions Actions) error {
	m := newModel(ctx, actions)
	p := tea.NewProgram(m, tea.WithContext(ctx))
	m.send = p.Send

	_, err := p.Run()
	m.shutdown()
	return err
}
