package pocket

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestSplitMessages(t *testing.T) {
	// One notification can carry several concatenated MCU& messages plus NUL
	// padding (PLAN.md §5); splitting mirrors Python's split_messages, which
	// splits at MCU& boundaries — "MCU&WIFIOMCU&OFF" is WIFIO + OFF.
	got := splitMessages("MCU&WIFIOMCU&OFF\x00\x00")
	want := []string{"MCU&WIFIO", "MCU&OFF"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("splitMessages = %q, want %q", got, want)
	}
	if got := splitMessages("   "); len(got) != 0 {
		t.Errorf("splitMessages(blank) = %q, want none", got)
	}
	// Text without the response prefix stays one frame (Python: split or [text]).
	got = splitMessages("no marker")
	if !reflect.DeepEqual(got, []string{"no marker"}) {
		t.Errorf("splitMessages(no marker) = %q", got)
	}
}

func TestDirParserCompleteness(t *testing.T) {
	const (
		ROWS = RspPrefix + "DIRS&"
		SUM  = RspPrefix + "DIRS_SUM&"
	)
	tests := []struct {
		name      string
		frames    []string
		wantDates []string
		wantErr   bool
	}{
		{
			name:      "exact duplicate rows and markers collapse to the announced count",
			frames:    []string{ROWS + "2026-12-12", ROWS + "2026-12-12", SUM + "001", SUM + "001"},
			wantDates: []string{"2026-12-12"},
		},
		{
			name:      "empty is valid only when announced zero",
			frames:    []string{SUM + "000", SUM + "000"},
			wantDates: []string{},
		},
		{
			name:    "missing end count is an error, not empty",
			frames:  []string{ROWS + "2026-12-12"},
			wantErr: true,
		},
		{
			name:    "conflicting end counts are rejected",
			frames:  []string{SUM + "001", SUM + "002"},
			wantErr: true,
		},
		{
			name:    "fewer distinct rows than announced is incomplete",
			frames:  []string{ROWS + "2026-12-12", SUM + "002"},
			wantErr: true,
		},
		{
			name:      "unsafe id is withheld from output but still counts",
			frames:    []string{ROWS + "../../etc", SUM + "001"},
			wantDates: []string{},
		},
		{
			name:      "device order of distinct dates is preserved",
			frames:    []string{ROWS + "2026-03-28", ROWS + "2026-03-26", ROWS + "2026-03-28", SUM + "002"},
			wantDates: []string{"2026-03-28", "2026-03-26"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newDirParser()
			for _, f := range tt.frames {
				p.keep(f)
			}
			dates, err := p.result()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("result() = %v, want error", dates)
				}
				return
			}
			if err != nil {
				t.Fatalf("result() error = %v", err)
			}
			if len(dates) != len(tt.wantDates) {
				t.Fatalf("result() = %v, want %v", dates, tt.wantDates)
			}
			for i := range dates {
				if dates[i] != tt.wantDates[i] {
					t.Fatalf("result() = %v, want %v", dates, tt.wantDates)
				}
			}
		})
	}
}

func TestFileListParserCompleteness(t *testing.T) {
	const (
		F    = RspPrefix + "F&"
		LIST = RspPrefix + "LIST&"
	)
	tests := []struct {
		name    string
		frames  []string
		want    []Recording
		wantErr bool
	}{
		{
			name: "exact duplicate rows and markers collapse to the announced count",
			frames: []string{
				F + "2026-12-12&20261212084335&18",
				F + "2026-12-12&20261212084335&18",
				LIST + "001", LIST + "001",
			},
			want: []Recording{{Date: "2026-12-12", Timestamp: "20261212084335", DurationS: 18}},
		},
		{
			name:   "empty is valid only when announced zero",
			frames: []string{LIST + "000"},
			want:   []Recording{},
		},
		{
			name:    "missing end count is an error, not empty",
			frames:  []string{F + "2026-12-12&20261212084335&18"},
			wantErr: true,
		},
		{
			name: "conflicting durations for one recording are rejected",
			frames: []string{
				F + "2026-12-12&20261212084335&18",
				F + "2026-12-12&20261212084335&19",
				LIST + "002",
			},
			wantErr: true,
		},
		{
			name:    "conflicting end counts are rejected",
			frames:  []string{LIST + "001", LIST + "002"},
			wantErr: true,
		},
		{
			name:    "malformed row is not counted, so the count cannot match",
			frames:  []string{F + "too&few", LIST + "001"},
			wantErr: true,
		},
		{
			name:    "a row from another date cannot satisfy the count",
			frames:  []string{F + "2026-12-11&20261211084335&18", LIST + "001"},
			wantErr: true,
		},
		{
			name:   "non-numeric duration becomes 0 (mirrors Python)",
			frames: []string{F + "2026-12-12&20261212084335&abc", LIST + "001"},
			want:   []Recording{{Date: "2026-12-12", Timestamp: "20261212084335", DurationS: 0}},
		},
		{
			name:   "unsafe name is withheld from output but still counts",
			frames: []string{F + "2026-12-12&bad/name&18", LIST + "001"},
			want:   []Recording{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newFileListParser("2026-12-12")
			for _, f := range tt.frames {
				p.keep(f)
			}
			recs, err := p.result()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("result() = %v, want error", recs)
				}
				return
			}
			if err != nil {
				t.Fatalf("result() error = %v", err)
			}
			if len(recs) != len(tt.want) {
				t.Fatalf("result() = %v, want %v", recs, tt.want)
			}
			for i := range recs {
				if recs[i] != tt.want[i] {
					t.Fatalf("result() = %v, want %v", recs, tt.want)
				}
			}
		})
	}
}

func TestKeepIgnoresForeignFrames(t *testing.T) {
	// Unsolicited/other-command frames must not feed the listing state.
	p := newFileListParser("2026-12-12")
	for _, f := range []string{RspPrefix + "STA&20261212", RspPrefix + "BAT&71", RspPrefix + "DIRS&2026-12-12"} {
		if p.keep(f) {
			t.Errorf("keep(%q) = true, want false", f)
		}
	}
	if _, err := p.result(); err == nil {
		t.Fatal("result() without an end count must be an error, not empty")
	}
}

func TestCollectDecodesSignals(t *testing.T) {
	// end-to-end through the signal decode + split + pred path, without D-Bus:
	// one notification carrying two coalesced frames with NUL padding.
	ch := make(chan *dbus.Signal, 2)
	ch <- &dbus.Signal{Body: []interface{}{
		"org.freedesktop.DBus.Properties",
		map[string]dbus.Variant{"Value": dbus.MakeVariant([]byte("MCU&BAT&71\x00MCU&BAT&71"))},
	}}
	close(ch)
	frames := collect(context.Background(), ch, time.Now().Add(time.Minute), isBATFrame, nil)
	want := []string{"MCU&BAT&71", "MCU&BAT&71"}
	if !reflect.DeepEqual(frames, want) {
		t.Fatalf("collect = %q, want %q", frames, want)
	}
}
