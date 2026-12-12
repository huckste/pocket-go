package pocket

// Recording control slice (PLAN.md §1.3): start/pause/resume/stop one
// recording on the device. Protocol contract verified on fw 1.8.9:
//
//	start → APP&STA  → MCU&STA&<opaque name>, STE 0→1, live audio begins
//	pause → APP&PAU  → MCU&PAU,               STE 1→2, audio stops
//	resume→ APP&RESU → MCU&RESU,               STE 2→1, audio resumes
//	stop  → APP&STO  → MCU&STO,                 STE →0, the clip is saved
//
// Each action command is written exactly once — never resent, even when its
// acknowledgement is late — and the outcome is decided by the device's own
// MCU&STE state read back after the action: an unverified outcome is a clear
// error, never a silent success. Every state read is scoped to the frames it
// needs (MCU&STE / MCU&USB / the action's own ack); unrelated frames are
// ignored, and the session key is never part of any error or return value.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/huckstes/pocket-go/internal/bluez"
)

// Normalised control actions.
const (
	recStart  = "start"
	recPause  = "pause"
	recResume = "resume"
	recStop   = "stop"
)

// Response frame prefixes owned by this slice.
const (
	recSTEPrefix = RspPrefix + "STE&"
	recUSBPrefix = RspPrefix + "USB&"
	recSTAPrefix = RspPrefix + "STA&"
)

// recPlan is one action's protocol contract: the command to write, the states
// the action is legal from, the state the device must show afterwards, and
// whether USB mass storage mode must be off first (start only).
type recPlan struct {
	name      string // normalised action word
	cmd       string // APP command body written exactly once
	expected  int    // post-action MCU&STE state the outcome must verify
	legalFrom []int  // pre-action states the action is legal from
	usbOff    bool   // start additionally requires USB mass storage mode off
}

func recPlanFor(action string) (recPlan, error) {
	switch action {
	case recStart:
		return recPlan{name: recStart, cmd: "STA", expected: 1, legalFrom: []int{0}, usbOff: true}, nil
	case recPause:
		return recPlan{name: recPause, cmd: "PAU", expected: 2, legalFrom: []int{1}}, nil
	case recResume:
		return recPlan{name: recResume, cmd: "RESU", expected: 1, legalFrom: []int{2}}, nil
	case recStop:
		return recPlan{name: recStop, cmd: "STO", expected: 0, legalFrom: []int{1, 2}}, nil
	}
	return recPlan{}, fmt.Errorf("unknown recording action %q: want start, pause, resume, or stop", action)
}

// allows reports whether the action is legal from the given pre-action state.
func (p recPlan) allows(state int) bool {
	for _, s := range p.legalFrom {
		if s == state {
			return true
		}
	}
	return false
}

// ControlRecording performs one recording control action on the recorder at
// mac: start, pause, resume, or stop. It returns the device state after the
// verified transition — 1 recording, 2 paused, 0 idle — plus the new clip's
// opaque name for start. Stop on an already idle device is a no-op success:
// nothing is written to the device.
//
// The current state and the action's legality are verified before the action
// command is written, and the state is verified again afterwards. The action
// command itself is written exactly once and never resent, so a late ack
// cannot produce a second action; an unverified outcome is a clear error.
// Unknown actions are rejected before any credential read or connection.
func ControlRecording(ctx context.Context, mac, action string) (int, string, error) {
	plan, err := recPlanFor(strings.ToLower(strings.TrimSpace(action)))
	if err != nil {
		return 0, "", err
	}
	s, err := recOpen(ctx, mac)
	if err != nil {
		return 0, "", err
	}
	defer s.Close()

	// Pre-check: the state must be known and the action legal from it. An
	// unknown state (no or conflicting MCU&STE answer) refuses every action.
	pre, err := queryState(ctx, s)
	if err != nil {
		return 0, "", fmt.Errorf("cannot %s: %w", plan.name, err)
	}
	if plan.name == recStop && pre == 0 {
		return 0, "", nil // already idle: no-op success, nothing is sent
	}
	if !plan.allows(pre) {
		return 0, "", fmt.Errorf("cannot %s: the device is %s (MCU&STE&%d)", plan.name, StateName(pre), pre)
	}
	if plan.usbOff {
		usb, err := recQueryUSB(ctx, s)
		if err != nil {
			return 0, "", fmt.Errorf("cannot start: %w", err)
		}
		if usb != 0 {
			return 0, "", fmt.Errorf("cannot start: USB mass storage mode is on (MCU&USB&%d); turn it off before recording", usb)
		}
	}

	// The action command is written exactly once — never resent, even when
	// its ack is late. The write error is diagnostic only: the state read
	// back below decides the outcome.
	writeErr := s.Write(AppPrefix + plan.cmd)
	ack, name := recAckWindow(ctx, s, plan)

	post, postErr := queryState(ctx, s)
	if postErr == nil && post == plan.expected {
		return plan.expected, name, nil
	}
	return 0, "", recUnverified(plan, writeErr, ack, post, postErr)
}

// RecordingState returns the device's current recording state from its own
// status frames: 0 idle, 1 recording, 2 paused. It is read-only: it writes
// exactly one query command (APP&STE) and never mutates device state.
func RecordingState(ctx context.Context, mac string) (int, error) {
	s, err := recOpen(ctx, mac)
	if err != nil {
		return 0, err
	}
	defer s.Close()
	return queryState(ctx, s)
}

// recOpen loads the session key, connects, and authenticates — the same
// bring-up as the other pocket operations. The key stays in memory only and
// is never part of any error or return value.
func recOpen(ctx context.Context, mac string) (*bluez.Session, error) {
	key, err := LoadSessionKey()
	if err != nil {
		return nil, err
	}
	s, err := bluez.Open(ctx, mac)
	if err != nil {
		return nil, err
	}
	if err := authenticate(ctx, s, key); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// queryState reads the current device state with a single APP&STE query.
// A missing or conflicting answer is an error: the state must be verified
// before any action is allowed, and no state is inferred from silence.
func queryState(ctx context.Context, s *bluez.Session) (int, error) {
	if err := s.Write(AppPrefix + "STE"); err != nil {
		return 0, fmt.Errorf("write APP&STE: %w", err)
	}
	var (
		state    int
		known    bool
		conflict bool
	)
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			n, ok := recSTEState(f)
			if !ok {
				return false
			}
			if !known {
				state, known = n, true
			} else if state != n {
				conflict = true
			}
			return false // STE frames feed the state, not an output list
		},
		func() bool { return known })
	if !known {
		return 0, fmt.Errorf("no MCU&STE&<state> reply within %s — the device state could not be verified", ReplyWindow)
	}
	if conflict {
		return 0, errors.New("conflicting MCU&STE states within one reply window — the device state could not be verified")
	}
	return state, nil
}

// recQueryUSB reads USB mass storage mode with a single APP&GET&USB query.
// Start refuses when the mode is on; an unverifiable answer is an error,
// never a silent pass.
func recQueryUSB(ctx context.Context, s *bluez.Session) (int, error) {
	if err := s.Write(AppPrefix + "GET&USB"); err != nil {
		return 0, fmt.Errorf("write APP&GET&USB: %w", err)
	}
	var (
		mode     int
		known    bool
		conflict bool
	)
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			v, ok := strings.CutPrefix(f, recUSBPrefix)
			if !ok || !allDigits(v) {
				return false
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				return false
			}
			if !known {
				mode, known = n, true
			} else if mode != n {
				conflict = true
			}
			return false // USB frames feed the guard, not an output list
		},
		func() bool { return known })
	if !known {
		return 0, fmt.Errorf("no MCU&USB&<0|1> reply within %s — USB mass storage mode could not be verified", ReplyWindow)
	}
	if conflict {
		return 0, errors.New("conflicting MCU&USB replies within one reply window — USB mass storage mode could not be verified")
	}
	return mode, nil
}

// recAckWindow drains recorder notifications for one action exchange, keeping
// only the action's own ack (and the new clip's name for start). It ends
// early once the ack arrives plus quietTail of silence; foreign frames are
// ignored, never leaked into the result. The ack is corroborating evidence
// only — the state read back after the action decides the outcome.
func recAckWindow(ctx context.Context, s *bluez.Session, plan recPlan) (bool, string) {
	var (
		ack  bool
		name string
	)
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			switch {
			case plan.name == recStart && strings.HasPrefix(f, recSTAPrefix):
				ack = true
				// The clip name is opaque: keep it only as a safe path
				// component, mirroring the listing rules (PLAN.md §1.3).
				if n := f[len(recSTAPrefix):]; name == "" && isSafeID(n) {
					name = n
				}
			case f == RspPrefix+plan.cmd:
				ack = true
			}
			return false // ack frames feed the diagnostics, not an output list
		},
		func() bool { return ack })
	return ack, name
}

// recUnverified describes an unverified action outcome: what was sent exactly
// once, what was observed, and what the action required. It never contains
// the session key.
func recUnverified(plan recPlan, writeErr error, ack bool, post int, queryErr error) error {
	var facts []string
	if writeErr != nil {
		facts = append(facts, "write error: "+writeErr.Error())
	}
	if !ack {
		facts = append(facts, "no "+recAckName(plan)+" within "+ReplyWindow.String())
	}
	if queryErr != nil {
		facts = append(facts, "state verification failed: "+queryErr.Error())
	} else {
		facts = append(facts, fmt.Sprintf("device state is %s (MCU&STE&%d)", StateName(post), post))
	}
	return fmt.Errorf("%s outcome unverified: the %s command was written exactly once and was not resent (%s); expected state %d — re-check the device state before acting again",
		plan.name, plan.cmd, strings.Join(facts, "; "), plan.expected)
}

// recAckName names the frame an action's exchange must produce.
func recAckName(plan recPlan) string {
	if plan.name == recStart {
		return recSTAPrefix + "<name>"
	}
	return RspPrefix + plan.cmd
}

// recSTEState parses a well-formed MCU&STE&<n> frame, reporting the state.
func recSTEState(f string) (int, bool) {
	v, ok := strings.CutPrefix(f, recSTEPrefix)
	if !ok || !allDigits(v) {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, false
	}
	return n, true
}

// StateName names the documented recording states: 0 idle, 1 recording,
// 2 paused. It backs both the package's error messages and the CLI output.
func StateName(state int) string {
	switch state {
	case 0:
		return "idle"
	case 1:
		return "recording"
	case 2:
		return "paused"
	default:
		return fmt.Sprintf("state %d", state)
	}
}
